package snapshot

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	largestListed = 10
	listed        = 50 // the most lines of any other list, but for what --exclude left out
)

// blank reports a rune that strconv.Quote leaves as it is although it shows as nothing or as a space.
func blank(r rune) bool {
	return unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) ||
		r == '\u2800' || r == '\U00016fe4' || r == '\U0001d159'
}

// quote returns a name in quotes and escaped, so that no name can look like a line of the command, trailing
// blanks show, and nothing in it is invisible or moves the cursor.
func quote(s string) string {
	var b strings.Builder
	for _, r := range strconv.Quote(s) {
		switch {
		case !blank(r):
			b.WriteRune(r)
		case r > 0xffff:
			fmt.Fprintf(&b, `\U%08x`, r)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}

// Show returns a message as it may be printed: as it is, or quoted and escaped when it holds anything that
// is not printable, such as a newline, a terminal escape or a bidirectional control.
func Show(s string) string {
	if utf8.ValidString(s) && strings.IndexFunc(s, func(r rune) bool { return !strconv.IsPrint(r) || blank(r) }) < 0 {
		return s
	}
	return quote(s)
}

// Summary says what the snapshot holds and what was left out. With no hit its last line is the commit.
func (s *Snapshot) Summary() string {
	var b strings.Builder
	var regular []entry
	var outside []string
	var links int
	var checkout int64
	for _, f := range s.files {
		checkout += (f.size + 4095) / 4096 * 4096
		if !f.link {
			regular = append(regular, f)
			continue
		}
		links++
		if pointsOutside(f) {
			outside = append(outside, quote(f.path)+" -> "+quote(f.target))
		}
	}
	slices.SortStableFunc(regular, func(x, y entry) int { return cmp.Compare(y.size, x.size) })

	fmt.Fprintf(&b, "folder: %s\n", quote(s.root))
	if s.outer != "" {
		fmt.Fprintf(&b, "inside a larger Git work tree, at %s: only this folder goes in, without history; that "+
			"repository's ignore rules above the folder do not apply, so files it ignores may go in\n", quote(s.outer))
	}
	fmt.Fprintf(&b, "files: %d, about %s checked out\n", len(s.files), bytesText(checkout))
	b.WriteString("by top-level entry:\n")
	lines(&b, byTop(s.files), listed, seeAll)
	b.WriteString("largest files:\n")
	largest := make([]string, len(regular))
	for i, f := range regular {
		largest[i] = bytesText(f.size) + "  " + quote(f.path)
	}
	lines(&b, largest, largestListed, seeAll)
	b.WriteString("always: work that is not committed is included; ignore rules outside the folder do not apply " +
		"(your global ignore file, .git/info/exclude, a .gitignore in a directory above); a file that a .gitignore " +
		"in the folder excludes is left out even if the repository tracks it; empty directories are not included; " +
		"links are stored, not followed\n")
	if len(s.dotGit) > 0 {
		fmt.Fprintf(&b, "left out: %s, the folder's own repository\n", strings.Join(quoted(s.dotGit), " and "))
	}
	if len(s.excluded) > 0 {
		fmt.Fprintf(&b, "left out by --exclude, not reviewed: %d\n", len(s.excluded))
		lines(&b, quoted(s.excluded), len(s.excluded), "")
	}
	fmt.Fprintf(&b, "left out by .gitignore: %d (a directory counts once)\n", len(s.ignored))
	lines(&b, quoted(s.ignored), listed, seeEvery)
	fmt.Fprintf(&b, "nested repositories, not included: %d\n", len(s.nested))
	lines(&b, quoted(s.nested), listed, seeEvery)
	fmt.Fprintf(&b, "special files, not included: %d\n", len(s.special))
	lines(&b, quoted(s.special), listed, seeEvery)
	fmt.Fprintf(&b, "symbolic links: %d, pointing outside the folder: %d\n", links, len(outside))
	lines(&b, outside, listed, seeAll)
	if s.HitCount == 0 {
		fmt.Fprintf(&b, "secret scan: no hit\ncommit %s\n", s.Commit)
		return b.String()
	}
	fmt.Fprintf(&b, "secret scan: %d hits\n", s.HitCount)
	for _, h := range s.Hits {
		where := "line " + strconv.Itoa(h.Line)
		if h.Line == 0 {
			where = "line 0 (the file name)"
		}
		fmt.Fprintf(&b, "  %s  %s  %s\n", h.Rule, quote(h.Path), where)
	}
	if more := s.HitCount - len(s.Hits); more > 0 {
		fmt.Fprintf(&b, "  and %d more\n", more)
	}
	b.WriteString("remove each secret, or leave the file out with --exclude PATH (it is then not reviewed)\n")
	return b.String()
}

// List names every file that goes in and then every name that is left out, with why, one per line.
func (s *Snapshot) List() string {
	var b strings.Builder
	b.WriteString("every file that goes in:\n")
	for _, f := range s.files {
		fmt.Fprintf(&b, "  %s\n", quote(f.path))
	}
	b.WriteString("every name left out, and why:\n")
	var left int
	for _, group := range []struct {
		why   string
		names []string
	}{
		{"ignored by .gitignore", s.ignored},
		{"nested repository", s.nested},
		{"special file", s.special},
		{"--exclude", s.excluded},
		{"the folder's own repository", s.dotGit},
	} {
		for _, name := range group.names {
			fmt.Fprintf(&b, "  %s  %s\n", quote(name), group.why)
		}
		left += len(group.names)
	}
	if left == 0 {
		b.WriteString("  none\n")
	}
	return b.String()
}

// byTop is one line for each file and directory at the top of the folder, with how much of it goes in, the
// largest first.
func byTop(files []entry) []string {
	type top struct {
		name  string
		count int
		size  int64
	}
	var tops []top
	at := map[string]int{}
	for _, f := range files {
		name, _, below := strings.Cut(f.path, "/")
		if below {
			name += "/"
		}
		i, ok := at[name]
		if !ok {
			i = len(tops)
			at[name], tops = i, append(tops, top{name: name})
		}
		tops[i].count++
		tops[i].size += f.size
	}
	slices.SortFunc(tops, func(x, y top) int { return cmp.Or(cmp.Compare(y.size, x.size), strings.Compare(x.name, y.name)) })
	out := make([]string, len(tops))
	for i, t := range tops {
		count := "1 file"
		if t.count != 1 {
			count = strconv.Itoa(t.count) + " files"
		}
		out[i] = bytesText(t.size) + "  " + quote(t.name) + "  " + count
	}
	return out
}

// pointsOutside reports whether a link leaves the folder once it is checked out somewhere else.
func pointsOutside(f entry) bool {
	to := path.Join(path.Dir(f.path), f.target)
	return path.IsAbs(f.target) || to == ".." || strings.HasPrefix(to, "../")
}

func quoted(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = quote(n)
	}
	return out
}

// seeAll ends a count of what a list of files that go in does not show, and seeEvery one of what a list of
// names left out does not show.
const (
	seeAll   = " (run with --list for every file)"
	seeEvery = " (run with --list for every one)"
)

// lines writes a list, indented, and says how many of it were not written.
func lines(b *strings.Builder, list []string, limit int, hint string) {
	for _, line := range list[:min(len(list), limit)] {
		fmt.Fprintf(b, "  %s\n", line)
	}
	if len(list) > limit {
		fmt.Fprintf(b, "  and %d more%s\n", len(list)-limit, hint)
	}
}

func bytesText(n int64) string {
	if n < 1<<20 {
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}
