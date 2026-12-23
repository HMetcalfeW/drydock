// Package snapshot packs a folder as a one-commit Git snapshot, scans it for secrets and sends it to
// drydock's orchestration gateway.
//
// The scan has two known limits: it does not see a token in UTF-16 text, and it does not look for tokens
// inside a file name.
package snapshot

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Hit is a secret the scan found. It never holds the value. Line 0 means the file name is the finding.
type Hit struct {
	Rule, Path string
	Line       int
}

const (
	scanWindow = 64 << 10
	// scanOverlap is carried from one read to the next. It is longer than the shortest text any rule
	// matches, so a token that spans two reads, or sits in a very long line, is still found.
	scanOverlap = 512
)

type rule struct {
	name string
	has  []string // the expression runs only where one of these occurs
	re   *regexp.Regexp
	// sample ends a match that is a published example, not a secret.
	sample string
}

func newRule(name, expr string, has ...string) rule {
	return rule{name: name, has: has, re: regexp.MustCompile(expr)}
}

var contentRules = []rule{
	newRule("private-key", `-----BEGIN [A-Z0-9 ]{0,40}PRIVATE KEY`, "PRIVATE KEY"),
	{name: "aws-access-key-id", has: []string{"AKIA", "ASIA"}, re: regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), sample: "EXAMPLE"},
	newRule("github-token", `gh[pousr]_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9]{22}_`, "gh", "github_pat_"),
	newRule("anthropic-key", `sk-ant-[A-Za-z0-9_-]{24}`, "sk-ant-"),
	newRule("openrouter-key", `sk-or-v1-[A-Za-z0-9]{32}`, "sk-or-v1-"),
	newRule("openai-key", `\bsk-(?:(?:proj|svcacct|admin)-[A-Za-z0-9_-]{32}|[A-Za-z0-9]{48})`, "sk-"),
	newRule("slack-token", `xox[abeoprs]-[0-9A-Za-z-]{20}|xapp-[0-9]-[A-Z0-9]{8,12}-[0-9]{8}`, "xox", "xapp-"),
	newRule("stripe-key", `(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{20}`, "_live_", "_test_"),
	newRule("google-api-key", `AIza[0-9A-Za-z_-]{35}|GOCSPX-[0-9A-Za-z_-]{28}`, "AIza", "GOCSPX-"),
}

var npmToken = newRule("npmrc-auth-token", `_authToken`, "_authToken")

// envSamples are the .env files that hold names for others to fill in. Their content is scanned like any.
var envSamples = []string{".env.example", ".env.sample", ".env.template", ".env.dist"}

// nameRule is the rule that a file's name alone breaks, or "".
func nameRule(p string) string {
	base := strings.ToLower(path.Base(p))
	switch {
	case base == ".env" || strings.HasPrefix(base, ".env.") && !slices.Contains(envSamples, base):
		return "env-file"
	case base == ".netrc":
		return "netrc-file"
	case base == "id_rsa" || base == "id_ed25519":
		return "ssh-key-file"
	case path.Ext(base) == ".p12" || path.Ext(base) == ".pfx":
		return "pkcs12-file"
	}
	return ""
}

// scanStream calls report once for each rule and line a match starts on, holding one window in memory.
func scanStream(r io.Reader, rules []rule, report func(rule string, line int)) error {
	type found struct {
		rule string
		line int
	}
	seen := map[found]bool{}
	buf := make([]byte, scanOverlap+scanWindow)
	newline := []byte{'\n'}
	kept, line := 0, 1 // line is the line that buf[0] is on
	for first := true; ; first = false {
		n, err := io.ReadFull(r, buf[kept:])
		data := buf[:kept+n]
		for _, rl := range rules {
			if !slices.ContainsFunc(rl.has, func(s string) bool { return bytes.Contains(data, []byte(s)) }) {
				continue
			}
			at, on := 0, line
			for _, m := range rl.re.FindAllIndex(data, -1) {
				// A match at the start of a carried window was whole in the one before; here \b cannot see
				// the byte in front of it.
				if m[0] == 0 && !first {
					continue
				}
				// One at the end of a window that more follows may go on, which the next window shows.
				if m[1] == len(data) && err == nil {
					continue
				}
				if rl.sample != "" && bytes.HasSuffix(data[m[0]:m[1]], []byte(rl.sample)) {
					continue
				}
				on += bytes.Count(data[at:m[0]], newline)
				at = m[0]
				if key := (found{rl.name, on}); !seen[key] {
					seen[key] = true
					report(rl.name, on)
				}
			}
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil
		}
		if err != nil {
			return err
		}
		cut := len(data) - scanOverlap
		line += bytes.Count(data[:cut], newline)
		kept = copy(buf, data[cut:])
	}
}

// scan reads the blobs back from the object store, so it covers exactly the bytes that would leave. It also
// fills in where each link points.
func (g *git) scan(ctx context.Context, files []entry) (hits []Hit, err error) {
	paths := map[string][]string{}      // by object
	links := map[string]*bytes.Buffer{} // by object
	var oids []string
	for _, f := range files {
		if _, ok := paths[f.oid]; !ok {
			oids = append(oids, f.oid)
		}
		paths[f.oid] = append(paths[f.oid], f.path)
		if f.link {
			links[f.oid] = &bytes.Buffer{}
		}
		if name := nameRule(f.path); name != "" {
			hits = append(hits, Hit{Rule: name, Path: f.path})
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := g.command(ctx, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(strings.Join(oids, "\n") + "\n")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	found, err := scanBatch(bufio.NewReader(stdout), oids, paths, links)
	if err != nil {
		cancel()
		_ = cmd.Wait()
		return nil, err
	}
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("git cat-file failed: %w", err)
	}
	for i, f := range files {
		if f.link {
			files[i].target = links[f.oid].String()
		}
	}
	hits = append(hits, found...)
	slices.SortFunc(hits, func(a, b Hit) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), cmp.Compare(a.Line, b.Line), strings.Compare(a.Rule, b.Rule))
	})
	return hits, nil
}

// scanBatch scans the answer of git cat-file --batch for oids, and fails when any blob is missing or short.
// A blob that has a buffer in links is copied into it.
func scanBatch(r *bufio.Reader, oids []string, paths map[string][]string, links map[string]*bytes.Buffer) (hits []Hit, err error) {
	for _, oid := range oids {
		header, err := r.ReadString('\n')
		fields := strings.Fields(header)
		if err != nil || len(fields) != 3 || fields[0] != oid || fields[1] != "blob" {
			return nil, errors.New("git cat-file did not return a blob that was to be scanned")
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("git cat-file gave no size: %w", err)
		}
		rules := contentRules
		isNpmrc := func(p string) bool { return strings.EqualFold(path.Base(p), ".npmrc") }
		if slices.ContainsFunc(paths[oid], isNpmrc) {
			rules = append(slices.Clone(rules), npmToken)
		}
		body := &io.LimitedReader{R: r, N: size}
		var content io.Reader = body
		if b := links[oid]; b != nil {
			content = io.TeeReader(body, b)
		}
		err = scanStream(content, rules, func(name string, line int) {
			for _, p := range paths[oid] {
				if name != npmToken.name || isNpmrc(p) {
					hits = append(hits, Hit{Rule: name, Path: p, Line: line})
				}
			}
		})
		if err != nil || body.N != 0 {
			return nil, errors.Join(errors.New("git cat-file ended inside a blob"), err)
		}
		if _, err := r.Discard(1); err != nil {
			return nil, fmt.Errorf("git cat-file ended early: %w", err)
		}
	}
	return hits, nil
}
