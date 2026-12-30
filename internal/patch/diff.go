package patch

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// The parser reads all of a patch against the grammar of git diff --binary --full-index --no-renames, and
// refuses a line outside it. git apply is more lenient: it passes over text between files, and applies a patch
// that has no "diff --git" line, so a lenient reader would miss a file that git apply changes.

const (
	noNewline   = `\ No newline at end of file`
	binaryStart = "GIT binary patch"
)

var (
	errGrammar = errors.New("the patch holds a line that is not git diff output")
	errPath    = errors.New("the patch names a path that leaves the work tree or enters .git")
	errLink    = errors.New("the patch adds or changes a symbolic link or a submodule")
	errMoved   = errors.New("the patch renames or copies a file")
	errEmpty   = errors.New("the patch changes no file")
)

// movedHeaders start the extended headers that git writes when it looks for renames, copies or rewrites.
var movedHeaders = []string{
	"similarity index ", "dissimilarity index ", "rename from ", "rename to ", "copy from ", "copy to ",
}

var (
	indexLine  = regexp.MustCompile(`^index [0-9a-f]{40}\.\.[0-9a-f]{40}( [0-9]{6})?$`)
	hunkLine   = regexp.MustCompile(`^@@ -[0-9]{1,9}(?:,([0-9]{1,9}))? \+[0-9]{1,9}(?:,([0-9]{1,9}))? @@(?: .*)?$`)
	binaryKind = regexp.MustCompile(`^(?:literal|delta) (?:0|[1-9][0-9]{0,9})$`)
	binaryData = regexp.MustCompile("^[A-Za-z][0-9A-Za-z!#$%&()*+;<=>?@^_`{|}~-]+$")
)

// fileDiff is what one "diff --git" section does.
type fileDiff struct {
	name               string
	executable, binary bool
}

// lines is a patch and how far it has been read.
type lines struct {
	all []string
	at  int
}

func (l *lines) peek() string {
	if l.at < len(l.all) {
		return l.all[l.at]
	}
	return ""
}

func (l *lines) next() (string, bool) {
	if l.at >= len(l.all) {
		return "", false
	}
	l.at++
	return l.all[l.at-1], true
}

// take reads the next line if it starts with prefix, and returns the rest of it.
func (l *lines) take(prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(l.peek(), prefix)
	if !ok {
		return "", false
	}
	l.at++
	return rest, true
}

// Path is one path the patch changes.
type Path struct {
	Name      string // as the patch names it, and so not safe to print as it is
	Sensitive bool
	Binary    bool // its change is written as data, which cannot be read in the patch
}

// ControlLines are the numbers of the lines of body that hold a character which can hide or reorder text on a
// screen: a control character other than tab, newline and carriage return, or a bidirectional control.
// git writes such a character in a file's name as an escape, and binary data as printable ASCII.
func ControlLines(body []byte) []int {
	var found []int
	line := 1
	for _, r := range string(body) {
		switch {
		case r == '\n':
			line++
		case r == '\t' || r == '\r':
		case unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r):
			if len(found) == 0 || found[len(found)-1] != line {
				found = append(found, line)
			}
		}
	}
	return found
}

// Parse reads every line of a patch and returns the paths it changes, the sensitive ones first. It refuses a
// symbolic link, a submodule, and a path that is absolute, goes up or enters .git. A file's mode is the patch's
// own claim: for a file that has another mode git only warns and keeps it, so an executable file can pass for
// one that is not.
func Parse(patch []byte) ([]Path, error) {
	if len(patch) == 0 {
		return nil, errEmpty
	}
	text, ended := strings.CutSuffix(string(patch), "\n")
	if !ended {
		return nil, errGrammar
	}
	l := &lines{all: strings.Split(text, "\n")}
	var paths []Path
	at := map[string]int{}
	for l.at < len(l.all) {
		f, err := l.file()
		if err != nil {
			return nil, err
		}
		i, ok := at[f.name]
		if !ok {
			i = len(paths)
			at[f.name], paths = i, append(paths, Path{Name: f.name})
		}
		paths[i].Sensitive = paths[i].Sensitive || f.executable || sensitive(f.name)
		paths[i].Binary = paths[i].Binary || f.binary
	}
	slices.SortStableFunc(paths, func(x, y Path) int {
		switch {
		case x.Sensitive == y.Sensitive:
			return 0
		case x.Sensitive:
			return -1
		}
		return 1
	})
	return paths, nil
}

// file reads one section: the "diff --git" line, the extended headers in git's order, and the content.
func (l *lines) file() (fileDiff, error) {
	var f fileDiff
	header, ok := l.take("diff --git ")
	if !ok {
		return f, errGrammar
	}
	newMode, added := l.take("new file mode ")
	var oldMode string
	deleted := false
	if !added {
		oldMode, deleted = l.take("deleted file mode ")
	}
	if !added && !deleted {
		if mode, ok := l.take("old mode "); ok {
			if oldMode = mode; oldMode == "" {
				return f, errGrammar
			}
			if newMode, ok = l.take("new mode "); !ok {
				return f, errGrammar
			}
		}
	}
	moded := added || deleted || oldMode != ""

	// A rename alone says nothing of the file's mode, so a moved link or submodule would pass unseen.
	if slices.ContainsFunc(movedHeaders, func(h string) bool { return strings.HasPrefix(l.peek(), h) }) {
		return f, errMoved
	}

	var indexMode string
	_, indexed := strings.CutPrefix(l.peek(), "index ")
	if indexed {
		line, _ := l.next()
		m := indexLine.FindStringSubmatch(line)
		// git puts the mode here exactly when no mode line has said it.
		if m == nil || (m[1] == "") != moded {
			return f, errGrammar
		}
		indexMode = strings.TrimPrefix(m[1], " ")
	}

	modes := []string{indexMode}
	if added || oldMode != "" && !deleted {
		modes = append(modes, newMode)
	}
	if deleted || oldMode != "" {
		modes = append(modes, oldMode)
	}
	for i, mode := range modes {
		switch mode {
		case "100644":
		case "100755":
			f.executable = true
		case "120000", "160000":
			return f, errLink
		case "":
			if i > 0 {
				return f, errGrammar
			}
		default:
			return f, errGrammar
		}
	}

	if f.name, ok = sameName(header); !ok {
		return f, errGrammar
	}
	if !inTree(f.name) {
		return f, errPath
	}

	switch next := l.peek(); {
	case next == binaryStart && indexed:
		f.binary = true
		return f, l.binary()
	case strings.HasPrefix(next, "--- ") && indexed:
		return f, l.text(f.name, added, deleted)
	// With no content: an empty file added or removed, or a change of mode alone.
	case indexed && (added || deleted):
	case !indexed && oldMode != "" && !deleted:
	default:
		return f, errGrammar
	}
	return f, nil
}

// text reads the two labels and the hunks of a file.
func (l *lines) text(name string, added, deleted bool) error {
	before, ok := l.take("--- ")
	if !ok || !label(before, "a/"+name, added) {
		return errGrammar
	}
	after, ok := l.take("+++ ")
	if !ok || !label(after, "b/"+name, deleted) {
		return errGrammar
	}
	for hunks := 0; ; hunks++ {
		if !strings.HasPrefix(l.peek(), "@@ ") {
			if hunks == 0 {
				return errGrammar
			}
			return nil
		}
		if err := l.hunk(); err != nil {
			return err
		}
	}
}

// hunk reads one hunk, as many lines as its header counts.
func (l *lines) hunk() error {
	header, _ := l.next()
	m := hunkLine.FindStringSubmatch(header)
	if m == nil {
		return errGrammar
	}
	before, after := count(m[1]), count(m[2])
	if before == 0 && after == 0 {
		return errGrammar
	}
	content := false // the last line was one of the file's, so a note may follow it
	for before > 0 || after > 0 {
		line, _ := l.next()
		if line == "" {
			return errGrammar
		}
		switch line[0] {
		case ' ':
			before, after = before-1, after-1
		case '-':
			before--
		case '+':
			after--
		default:
			if !content || line != noNewline {
				return errGrammar
			}
			content = false
			continue
		}
		if before < 0 || after < 0 {
			return errGrammar
		}
		content = true
	}
	if l.peek() == noNewline {
		l.at++
	}
	return nil
}

// count is a hunk's count of lines, one where the header leaves it out.
func count(s string) int {
	if s == "" {
		return 1
	}
	n, _ := strconv.Atoi(s) // at most nine digits
	return n
}

// binary reads the two parts of a binary change, forward and back, each ended by an empty line.
func (l *lines) binary() error {
	l.at++
	for range 2 {
		if line, _ := l.next(); !binaryKind.MatchString(line) {
			return errGrammar
		}
		for n := 0; ; n++ {
			line, ok := l.next()
			if ok && line == "" && n > 0 {
				break
			}
			if !binaryLine(line) {
				return errGrammar
			}
		}
	}
	return nil
}

// binaryLine reports that line is a line of base85 data: a letter for its length, 1 to 52 bytes, and five
// characters for every four.
func binaryLine(line string) bool {
	if !binaryData.MatchString(line) {
		return false
	}
	size := int(line[0]-'A') + 1
	if line[0] >= 'a' {
		size = int(line[0]-'a') + 27
	}
	return len(line) == 1+5*((size+3)/4)
}
