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
	fmt.Fprintf(&b, "files: %d, about %s checked out\n", len(s.files), bytesText(checkout))
	b.WriteString("largest files:\n")
	for _, f := range regular[:min(len(regular), largestListed)] {
		fmt.Fprintf(&b, "  %s  %s\n", bytesText(f.size), quote(f.path))
	}
	b.WriteString("always: empty directories are not included; a file that a .gitignore excludes is left out " +
		"even if the repository tracks it; links are stored, not followed\n")
	if s.dotGit != "" {
		fmt.Fprintf(&b, "left out: %s, the folder's own repository\n", quote(s.dotGit))
	}
	if len(s.excluded) > 0 {
		fmt.Fprintf(&b, "left out by --exclude, not reviewed: %d\n", len(s.excluded))
		lines(&b, quoted(s.excluded), len(s.excluded))
	}
	fmt.Fprintf(&b, "left out by .gitignore: %d (a directory counts once)\n", len(s.ignored))
	lines(&b, quoted(s.ignored), listed)
	fmt.Fprintf(&b, "nested repositories, not included: %d\n", len(s.nested))
	lines(&b, quoted(s.nested), listed)
	fmt.Fprintf(&b, "special files, not included: %d\n", len(s.special))
	lines(&b, quoted(s.special), listed)
	fmt.Fprintf(&b, "symbolic links: %d, pointing outside the folder: %d\n", links, len(outside))
	lines(&b, outside, listed)
	if len(s.Hits) == 0 {
		fmt.Fprintf(&b, "secret scan: no hit\ncommit %s\n", s.Commit)
		return b.String()
	}
	fmt.Fprintf(&b, "secret scan: %d hits\n", len(s.Hits))
	var hits []string
	for _, h := range s.Hits {
		where := "line " + strconv.Itoa(h.Line)
		if h.Line == 0 {
			where = "line 0 (the file name)"
		}
		hits = append(hits, h.Rule+"  "+quote(h.Path)+"  "+where)
	}
	lines(&b, hits, listed)
	b.WriteString("remove each secret, or leave the file out with --exclude PATH (it is then not reviewed)\n")
	return b.String()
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

// lines writes a list, indented, and says how many of it were not written.
func lines(b *strings.Builder, list []string, limit int) {
	for _, line := range list[:min(len(list), limit)] {
		fmt.Fprintf(b, "  %s\n", line)
	}
	if len(list) > limit {
		fmt.Fprintf(b, "  and %d more\n", len(list)-limit)
	}
}

func bytesText(n int64) string {
	if n < 1<<20 {
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}
