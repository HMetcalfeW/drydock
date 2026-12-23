package hack_test

// docs/threat-model.md says which test shows each claim. These tests keep those citations, and the links of
// README.md and of every page in docs/, pointing at something that exists. They do not show that a test proves
// what its row says.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	threatModelPage = "docs/threat-model.md"
	// The page cites more tests than this. Fewer means that rows were lost or that citationRe no longer
	// reads the way the page writes a citation.
	minThreatModelTests = 40
)

var (
	// testNameRe is a Go test's name wherever the page writes one; "Tested" is not one.
	testNameRe = regexp.MustCompile(`\bTest[A-Z0-9_]\w*`)
	// citationRe is the page's form of a citation: `TestName` (`path/to/file_test.go`), on one line or two.
	citationRe = regexp.MustCompile("`(Test[A-Z0-9_]\\w*)`\\s*\\(`([^`\\s]+\\.go)`\\)")

	codeSpanRe = regexp.MustCompile("`(?:[^`\n]|\n[^`\n])*`")
	// linkRes match the target of an inline link or image, of a reference definition and of an HTML link.
	linkRes = []*regexp.Regexp{
		regexp.MustCompile(`\]\(\s*<?([^)\s>]+)>?(?:\s+"[^"]*")?\s*\)`),
		regexp.MustCompile(`(?m)^ {0,3}\[[^\]]+\]:\s*<?([^\s>]+)>?`),
		regexp.MustCompile(`(?:href|src)="([^"]*)"`),
	}
	schemeRe     = regexp.MustCompile(`^(?:[a-zA-Z][a-zA-Z0-9+.-]*:|//)`)
	headingRe    = regexp.MustCompile(`^ {0,3}#{1,6}\s+(.*?)(?:\s+#+)?\s*$`)
	headingURLRe = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	htmlAnchorRe = regexp.MustCompile(`<a\s+(?:id|name)="([^"]+)"`)
)

type citedTest struct{ name, file string }

// citedTests returns the distinct citations of page, and the names whose first mention is not one.
func citedTests(page string) (cited []citedTest, bare []string) {
	atCitation := map[int]bool{}
	for _, m := range citationRe.FindAllStringSubmatchIndex(page, -1) {
		atCitation[m[2]] = true
		if c := (citedTest{name: page[m[2]:m[3]], file: page[m[4]:m[5]]}); !slices.Contains(cited, c) {
			cited = append(cited, c)
		}
	}
	seen := map[string]bool{}
	for _, m := range testNameRe.FindAllStringIndex(page, -1) {
		name := page[m[0]:m[1]]
		if !seen[name] && !atCitation[m[0]] {
			bare = append(bare, name)
		}
		seen[name] = true
	}
	return cited, bare
}

// declaredFunctions is the functions, methods aside, that the Go file declares. Build constraints are not
// applied: the end-to-end files carry one.
func declaredFunctions(file string) (map[string]bool, error) {
	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, decl := range parsed.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
			names[fn.Name.Name] = true
		}
	}
	return names, nil
}

// citationProblems says what is wrong with the tests that page cites, whose paths are relative to root.
func citationProblems(root, page string, minTests int) []string {
	cited, bare := citedTests(page)
	var problems []string
	for _, name := range bare {
		problems = append(problems, name+": its first mention is not `"+name+"` (`path/to/file_test.go`)")
	}
	different := map[string]bool{}
	for _, c := range cited {
		different[c.name] = true
		if !filepath.IsLocal(c.file) || !strings.HasSuffix(c.file, "_test.go") {
			problems = append(problems, c.name+": "+c.file+" is not a test file of this repository")
			continue
		}
		declared, err := declaredFunctions(filepath.Join(root, c.file))
		switch {
		case err != nil:
			problems = append(problems, c.name+": cannot read "+c.file+": "+err.Error())
		case !declared[c.name]:
			problems = append(problems, c.name+": not declared in "+c.file)
		}
	}
	if len(different) < minTests {
		problems = append(problems, fmt.Sprintf("the page cites %d different tests, fewer than %d", len(different), minTests))
	}
	return problems
}

// withoutFences is the Markdown text without its fenced code blocks, where nothing is a link or a heading.
func withoutFences(markdown string) string {
	var out []string
	fence := ""
	for _, line := range strings.Split(markdown, "\n") {
		start := strings.TrimLeft(line, " ")
		switch {
		case fence != "":
			if strings.HasPrefix(start, fence) {
				fence = ""
			}
		case strings.HasPrefix(start, "```"), strings.HasPrefix(start, "~~~"):
			fence = start[:3]
		default:
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// anchors is the fragments a Markdown file has on GitHub: one for each # heading (lower case, punctuation
// dropped, a hyphen for each space, -1, -2 and so on for a repeat) and one for each <a id> or <a name>.
func anchors(markdown string) map[string]bool {
	found := map[string]bool{}
	repeats := map[string]int{}
	text := withoutFences(markdown)
	for _, line := range strings.Split(text, "\n") {
		m := headingRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		var slug strings.Builder
		for _, r := range strings.ToLower(headingURLRe.ReplaceAllString(m[1], "$1")) {
			switch {
			case unicode.IsLetter(r), unicode.IsNumber(r), r == '-', r == '_':
				slug.WriteRune(r)
			case r == ' ':
				slug.WriteByte('-')
			}
		}
		name := slug.String()
		if n := repeats[name]; n > 0 {
			found[fmt.Sprintf("%s-%d", name, n)] = true
		} else {
			found[name] = true
		}
		repeats[name]++
	}
	for _, m := range htmlAnchorRe.FindAllStringSubmatch(codeSpanRe.ReplaceAllString(text, ""), -1) {
		found[m[1]] = true
	}
	return found
}

// linkProblems says which relative links and fragments of the Markdown file page, a slash path under root,
// point at nothing. Links with a scheme are not followed.
func linkProblems(root, page, markdown string) []string {
	var problems []string
	text := codeSpanRe.ReplaceAllString(withoutFences(markdown), "")
	for _, re := range linkRes {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			link := m[1]
			if schemeRe.MatchString(link) {
				continue
			}
			file, fragment, hasFragment := strings.Cut(link, "#")
			file, fileErr := url.PathUnescape(file)
			fragment, fragmentErr := url.PathUnescape(fragment)
			if fileErr != nil || fragmentErr != nil {
				problems = append(problems, link+": not a valid link")
				continue
			}
			target := page
			switch {
			case strings.HasPrefix(file, "/"): // GitHub reads it from the repository's root
				target = path.Clean(strings.TrimPrefix(file, "/"))
			case file != "":
				target = path.Join(path.Dir(page), file)
			}
			if !filepath.IsLocal(target) {
				problems = append(problems, link+": leaves the repository")
				continue
			}
			body := markdown
			if target != page {
				info, err := os.Stat(filepath.Join(root, target))
				switch {
				case err != nil:
					problems = append(problems, link+": "+target+" does not exist")
					continue
				case !hasFragment:
					continue
				case info.IsDir() || !strings.HasSuffix(target, ".md"):
					problems = append(problems, link+": a fragment can be checked only on a Markdown file")
					continue
				}
				data, err := os.ReadFile(filepath.Join(root, target)) //nolint:gosec // a repository file
				if err != nil {
					problems = append(problems, link+": cannot read "+target)
					continue
				}
				body = string(data)
			}
			if hasFragment && !anchors(body)[fragment] {
				problems = append(problems, link+": "+target+" has no heading or anchor #"+fragment)
			}
		}
	}
	return problems
}

func readThreatModel(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), threatModelPage))
	require.NoError(t, err)
	return string(data)
}

func TestThreatModelCitesTestsThatExist(t *testing.T) {
	t.Parallel()
	assert.Empty(t, citationProblems(repoRoot(t), readThreatModel(t), minThreatModelTests))
}

// TestDocLinksResolve covers relative links, fragments and images, Markdown and HTML alike.
func TestDocLinksResolve(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	guides, err := filepath.Glob(filepath.Join(root, "docs", "*.md"))
	require.NoError(t, err)
	pages := []string{"README.md"}
	for _, guide := range guides {
		pages = append(pages, path.Join("docs", filepath.Base(guide)))
	}
	require.Contains(t, pages, threatModelPage, "the pattern no longer finds the guides")
	for _, page := range pages {
		t.Run(page, func(t *testing.T) {
			t.Parallel()
			data, err := os.ReadFile(filepath.Join(root, page)) //nolint:gosec // a repository file
			require.NoError(t, err)
			assert.Empty(t, linkProblems(root, page, string(data)))
		})
	}
}

func TestThreatModelCitationCheck(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a", "one_test.go"), `//go:build e2e

package a

// func TestOnlyInAComment(t *testing.T) {}

type suite struct{}

func (suite) TestMethod() {}

func TestOne(t *testing.T) {}

func TestTwo(t *testing.T) {}
`, 0o600)
	writeFile(t, filepath.Join(root, "a", "code.go"), "package a\n\nfunc TestNotATest() {}\n", 0o600)
	writeFile(t, filepath.Join(root, "a", "broken_test.go"), "package a\n\nfunc TestBroken(\n", 0o600)

	cite := func(name, file string) string { return "`" + name + "` (`" + file + "`)" }
	one, two := cite("TestOne", "a/one_test.go"), cite("TestTwo", "a/one_test.go")
	for _, tc := range []struct {
		name string
		page string
		min  int
		want []string // one substring of each problem, in order
	}{
		{name: "cited in a table and in text", page: "| R1 | Cluster: " + one + ", " + two + " |\n", min: 2},
		{name: "name and file on two lines", page: "See `TestOne`\n(`a/one_test.go`).", min: 1},
		{name: "a later mention needs no file", page: one + " and again `TestOne`, then TestOne.", min: 1},
		{name: "a word that is not a test name", page: "Tested in part. Tests run. " + one, min: 1},
		{name: "a test that is not declared", page: cite("TestGone", "a/one_test.go"), min: 1,
			want: []string{"TestGone: not declared in a/one_test.go"}},
		{name: "a later citation of the wrong file", page: one + " " + cite("TestOne", "a/broken_test.go"), min: 1,
			want: []string{"TestOne: cannot read a/broken_test.go"}},
		{name: "a name only in a comment", page: cite("TestOnlyInAComment", "a/one_test.go"), min: 1,
			want: []string{"not declared"}},
		{name: "a method", page: cite("TestMethod", "a/one_test.go"), min: 1, want: []string{"not declared"}},
		{name: "a file that does not exist", page: cite("TestOne", "a/missing_test.go"), min: 1,
			want: []string{"cannot read a/missing_test.go"}},
		{name: "a file that is not a test file", page: cite("TestNotATest", "a/code.go"), min: 1,
			want: []string{"a/code.go is not a test file"}},
		{name: "a path out of the repository", page: cite("TestOne", "../a/one_test.go"), min: 1,
			want: []string{"not a test file of this repository"}},
		{name: "no file at all", page: one + " and `TestTwo`.", min: 1, want: []string{"TestTwo: its first mention is not"}},
		{name: "a file only at a later mention", page: "`TestTwo` then " + two, min: 1,
			want: []string{"TestTwo: its first mention is not"}},
		{name: "a name outside a code span", page: "TestTwo then " + two, min: 1,
			want: []string{"TestTwo: its first mention is not"}},
		{name: "the same test twice counts once", page: one + " " + one, min: 2,
			want: []string{"cites 1 different tests, fewer than 2"}},
		{name: "a pattern that reads nothing", page: "[TestOne](a/one_test.go)", min: 1,
			want: []string{"its first mention is not", "cites 0 different tests"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := citationProblems(root, tc.page, tc.min)
			require.Len(t, got, len(tc.want), "%q", got)
			for i, want := range tc.want {
				assert.Contains(t, got[i], want)
			}
		})
	}
}

func TestThreatModelLinkCheck(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "docs", "other.md"), "# Other page\n\n## The `size` limit, (by default)\n", 0o600)
	writeFile(t, filepath.Join(root, "test", "run.sh"), "#!/bin/sh\n", 0o600)
	const headings = "# Page\n\n## Who can reach it\n\n## Twice\n\n## Twice\n\n### A [link](other.md) here ##\n\n" +
		"<a id=\"by-hand\"></a>\n\n```sh\n## Fenced\n[fenced](nowhere.md)\n```\n\n"
	for _, tc := range []struct {
		name string
		body string
		want []string
	}{
		{name: "links that resolve", body: "[a](#who-can-reach-it) [b](#twice) [c](#twice-1) [d](#a-link-here) [e](#by-hand) " +
			"[f](other.md) [g](other.md#the-size-limit-by-default) [h](../test/run.sh) [i](../test) [j](/test/run.sh \"title\")\n\n" +
			"[ref]: ./other.md#other-page\n<a href=\"#page\">top</a>"},
		{name: "links that are not followed", body: "[a](https://example.invalid/x#y) [b](mailto:a@example.invalid) `[c](gone.md)`"},
		{name: "a heading that is not there", body: "[a](#no-such-heading)", want: []string{"has no heading or anchor #no-such-heading"}},
		{name: "a heading inside a code block", body: "[a](#fenced)", want: []string{"has no heading or anchor #fenced"}},
		{name: "a third repeat that is not there", body: "[a](#twice-2)", want: []string{"#twice-2"}},
		{name: "a file that does not exist", body: "[a](gone.md)", want: []string{"docs/gone.md does not exist"}},
		{name: "an image that does not exist", body: "![a](gone.png)", want: []string{"docs/gone.png does not exist"}},
		{name: "an anchor missing from another file", body: "[a](other.md#gone)", want: []string{"docs/other.md has no heading"}},
		{name: "a reference to nothing", body: "[ref]: gone.md", want: []string{"docs/gone.md does not exist"}},
		{name: "a fragment on a file that is not Markdown", body: "[a](../test/run.sh#L1)", want: []string{"only on a Markdown file"}},
		{name: "a link out of the repository", body: "[a](../../x.md)", want: []string{"leaves the repository"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			page := headings + tc.body + "\n"
			got := linkProblems(root, "docs/page.md", page)
			require.Len(t, got, len(tc.want), "%q", got)
			for i, want := range tc.want {
				assert.Contains(t, got[i], want)
			}
		})
	}
}
