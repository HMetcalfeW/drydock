package patch

import (
	"path"
	"slices"
	"strings"
)

// plain reports a name that git writes without quotes.
func plain(s string) bool {
	for i := range len(s) {
		if c := s[i]; c < 0x20 || c == 0x7f || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

// unquote reads the name in git's C-style quotes at the start of s, and returns what follows it.
func unquote(s string) (name, tail string, ok bool) {
	if !strings.HasPrefix(s, `"`) {
		return "", "", false
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"':
			return b.String(), s[i+1:], true
		case c < 0x20 || c == 0x7f:
			return "", "", false
		case c != '\\':
			b.WriteByte(c)
			continue
		}
		if i++; i == len(s) {
			break
		}
		if j := strings.IndexByte(`abfnrtv"\`, s[i]); j >= 0 {
			b.WriteByte("\a\b\f\n\r\t\v\"\\"[j])
			continue
		}
		// Three octal digits, and no NUL: a path ends at one.
		if i+2 >= len(s) || s[i] < '0' || s[i] > '3' || s[i+1] < '0' || s[i+1] > '7' || s[i+2] < '0' || s[i+2] > '7' {
			break
		}
		octal := (s[i]-'0')<<6 | (s[i+1]-'0')<<3 | (s[i+2] - '0')
		if octal == 0 {
			break
		}
		b.WriteByte(octal)
		i += 2
	}
	return "", "", false
}

// wholeName reads a name that is all of s, quoted or not.
func wholeName(s string) (string, bool) {
	if !strings.HasPrefix(s, `"`) {
		return s, plain(s)
	}
	name, tail, ok := unquote(s)
	return name, ok && tail == ""
}

// sameName is the name of a "diff --git" line, which names one file twice. git quotes both or neither. With no
// quotes the line has no mark between them, so they are told apart by their equal length.
func sameName(s string) (string, bool) {
	var a, b string
	switch n := (len(s) - 5) / 2; {
	case strings.HasPrefix(s, `"`):
		first, tail, ok := unquote(s)
		tail, spaced := strings.CutPrefix(tail, " ")
		second, rest, ok2 := unquote(tail)
		if !ok || !spaced || !ok2 || rest != "" {
			return "", false
		}
		a, b = first, second
	case n >= 1 && len(s) == 2*n+5 && s[n+2] == ' ' && plain(s):
		a, b = s[:n+2], s[n+3:]
	}
	name, ok := strings.CutPrefix(a, "a/")
	return name, ok && b == "b/"+name
}

// label reports that a "---" or "+++" line names want, or nothing where the file is not there on that side.
// git ends such a line with a tab when the name holds a space.
func label(s, want string, absent bool) bool {
	if absent {
		return s == "/dev/null"
	}
	if strings.Contains(want, " ") {
		var tabbed bool
		if s, tabbed = strings.CutSuffix(s, "\t"); !tabbed {
			return false
		}
	}
	name, ok := wholeName(s)
	return ok && name == want
}

// inTree refuses a path with a part that is empty, ".", ".." or ".git" in any letter case, as macOS ignores
// case. Other spellings that some file systems read as .git ("git~1", ".git.", ".git " and the like) pass here:
// git itself refuses them when it applies the patch.
func inTree(name string) bool {
	return !slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool {
		return part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git")
	})
}

// sensitive reports a path whose content runs on the reader's machine or in CI, or steers a tool or a model.
// It orders the list for the reader and refuses nothing.
func sensitive(name string) bool {
	parts := strings.Split(strings.ToLower(name), "/")
	for _, dir := range parts[:len(parts)-1] {
		switch dir {
		case ".github", ".claude", ".codex", ".githooks", "githooks", ".git-hooks", "git-hooks", ".husky", ".vscode",
			".cursor", ".devcontainer", ".circleci":
			return true
		}
	}
	base := parts[len(parts)-1]
	switch base {
	case "makefile", "gnumakefile", "dockerfile", "go.mod", "go.sum", "go.work", "go.work.sum", "claude.md",
		"claude.local.md", "agents.md", ".gitattributes", ".gitmodules", ".mcp.json", ".envrc",
		".pre-commit-config.yaml", ".devcontainer.json", "package.json", ".npmrc", ".yarnrc.yml", "pyproject.toml",
		"cargo.toml", "build.rs", "cmakelists.txt", ".gitlab-ci.yml", "procfile", "taskfile.yml", "justfile":
		return true
	}
	switch path.Ext(base) {
	case ".mk", ".sh", ".py", ".dockerfile", ".cmake":
		return true
	}
	return strings.HasPrefix(base, "dockerfile.") || strings.HasPrefix(base, "jenkinsfile") ||
		strings.HasSuffix(base, "_test.go")
}
