// Package snapshot packs a folder as a one-commit Git snapshot, scans it for secrets and sends it to
// drydock's orchestration gateway.
//
// The scan knows only some shapes and file names of secrets, so it misses things; docs/local-folders.md lists
// its limits. internal/secretrules holds the private key rules and more of the file names.
package snapshot

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/HMetcalfeW/drydock/internal/secretrules"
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
	// A header counts wherever it stands, in a string or a comment too. The first form needs no closing dashes.
	newRule(secretrules.PrivateKey, `-----BEGIN [A-Z0-9 ]{0,40}PRIVATE KEY|`+secretrules.PrivateKeyHeader,
		"PRIVATE KEY", "SECRET KEY BLOCK"),
	{name: "aws-access-key-id", has: []string{"AKIA", "ASIA"}, re: regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), sample: "EXAMPLE"},
	newRule("github-token", `gh[pousr]_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9]{22}_`, "gh", "github_pat_"),
	newRule("anthropic-key", `sk-ant-[A-Za-z0-9_-]{24}`, "sk-ant-"),
	newRule("openrouter-key", `sk-or-v1-[A-Za-z0-9]{32}`, "sk-or-v1-"),
	newRule("openai-key", `\bsk-(?:(?:proj|svcacct|admin)-[A-Za-z0-9_-]{32}|[A-Za-z0-9]{48})`, "sk-"),
	newRule("slack-token", `xox[abeoprs]-[0-9A-Za-z-]{20}|xapp-[0-9]-[A-Z0-9]{8,12}-[0-9]{8}`, "xox", "xapp-"),
	newRule("stripe-key", `(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{20}`, "_live_", "_test_"),
	newRule("google-api-key", `AIza[0-9A-Za-z_-]{35}|GOCSPX-[0-9A-Za-z_-]{28}`, "AIza", "GOCSPX-"),
	// A newer, routable token is longer and goes on after a dot; it starts the same way.
	newRule("gitlab-token", `glpat-[0-9A-Za-z_-]{20}`, "glpat-"),
}

var npmToken = newRule("npmrc-auth-token", `_authToken`, "_authToken")

// dockerLine is for a config.json in a .docker directory that cannot be read as JSON.
var dockerLine = newRule("docker-config-auth", `"(?:auth|password|identitytoken|registrytoken)"[ \t]{0,16}:[ \t]{0,16}"[^"\n]`,
	`"auth"`, `"password"`, `"identitytoken"`, `"registrytoken"`)

// maxConfigJSON is the largest config.json that is held whole, to be read as JSON.
const maxConfigJSON = 1 << 20

func isNpmrc(p string) bool { return strings.EqualFold(path.Base(p), ".npmrc") }

func isConfigJSON(p string) bool { return strings.EqualFold(path.Base(p), "config.json") }

func isInDocker(p string) bool {
	return isConfigJSON(p) && strings.EqualFold(path.Base(path.Dir(p)), ".docker")
}

// dockerLogin returns the line of "auths" when data holds a Docker login under it, and 0 when it does not.
// A login that a credential store keeps has an entry there with no value. ok is false when data is not JSON.
func dockerLogin(data []byte) (line int, ok bool) {
	if !json.Valid(data) {
		return 0, false
	}
	// Field names are matched as Docker matches them, in any case.
	var config struct {
		Auths map[string]struct{ Auth, Password, IdentityToken, RegistryToken string }
	}
	// The error is of a value of another type, which another program's config.json may hold; the rest is read.
	_ = json.Unmarshal(data, &config)
	for _, a := range config.Auths {
		if a.Auth != "" || a.Password != "" || a.IdentityToken != "" || a.RegistryToken != "" {
			lower := bytes.ToLower(data)
			return 1 + bytes.Count(lower[:max(bytes.Index(lower, []byte(`"auths"`)), 0)], []byte{'\n'}), true
		}
	}
	return 0, true
}

// scanConfig looks for a Docker login in a blob that is at some path a config.json. The name of its directory
// does not decide: the folder that was given may itself be .docker.
func scanConfig(data []byte, paths []string, hits *hitList) error {
	line, ok := dockerLogin(data)
	for _, p := range paths {
		switch {
		case line > 0 && isConfigJSON(p):
			hits.add(Hit{Rule: dockerLine.name, Path: p, Line: line})
		case !ok && isInDocker(p):
			err := scanStream(bytes.NewReader(data), []rule{dockerLine}, func(name string, line int) {
				hits.add(Hit{Rule: name, Path: p, Line: line})
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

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
	case base == ".pypirc":
		return "pypirc-file"
	case base == "id_rsa" || base == "id_ed25519":
		return "ssh-key-file"
	case path.Ext(base) == ".p12" || path.Ext(base) == ".pfx":
		return "pkcs12-file"
	}
	return secretrules.FileRule(p)
}

// compareHits is the order hits are printed in.
func compareHits(a, b Hit) int {
	return cmp.Or(strings.Compare(a.Path, b.Path), cmp.Compare(a.Line, b.Line), strings.Compare(a.Rule, b.Rule))
}

// hitList counts every hit and holds only those that can be printed: a large file of secrets has millions.
type hitList struct {
	first []Hit // in print order, at most listed
	total int
}

func (l *hitList) add(h Hit) {
	l.total++
	if i, _ := slices.BinarySearchFunc(l.first, h, compareHits); i < listed {
		l.first = slices.Insert(l.first, i, h)
		l.first = l.first[:min(len(l.first), listed)]
	}
}

// linesOnce lets through each line once of those that two sources name, each in rising order, however their
// calls are interleaved. A line is held only while the other source may still name it.
type linesOnce struct{ held [2][]int }

// The two sources of private key lines.
const (
	plainKeys = iota
	encodedKeys
)

// first reports whether the other source has not named line.
func (l *linesOnce) first(source, line int) bool {
	if _, named := slices.BinarySearch(l.held[1-source], line); named {
		return false
	}
	l.held[source] = append(l.held[source], line)
	return true
}

// passed says that source names no line before from from now on.
func (l *linesOnce) passed(source, from int) {
	i, _ := slices.BinarySearch(l.held[1-source], from)
	l.held[1-source] = l.held[1-source][i:]
}

// scanBlob scans a blob with the rules, and for private keys in base64, which show no header until they are
// decoded. It reports a rule and a line once, a line with a key of each kind too.
func scanBlob(r io.Reader, rules []rule, report func(rule string, line int)) error {
	var once linesOnce
	encoded := secretrules.NewEncodedKeys(func(line int) {
		if once.first(encodedKeys, line) {
			report(secretrules.PrivateKey, line)
		}
	})
	plain := func(name string, line int) {
		if name != secretrules.PrivateKey || once.first(plainKeys, line) {
			report(name, line)
		}
	}
	// The encoded scanner is given what the rules are about to search, and is never a step behind them, so few
	// lines are held.
	err := scanWindows(io.TeeReader(r, encoded), rules, plain, func(line int) {
		once.passed(plainKeys, line)
		once.passed(encodedKeys, encoded.From())
	})
	if err != nil {
		return err
	}
	encoded.Close()
	return nil
}

// scanStream calls report once for each rule and line a match starts on, holding one window in memory.
func scanStream(r io.Reader, rules []rule, report func(rule string, line int)) error {
	return scanWindows(r, rules, report, func(int) {})
}

// scanWindows is scanStream that also calls passed, after each window that more follows, with a line that no
// later report comes before.
func scanWindows(r io.Reader, rules []rule, report func(rule string, line int), passed func(line int)) error {
	// The last line reported for each rule. No match holds a newline, so a rule's lines only go up from one
	// window to the next, and nothing more is kept.
	last := make([]int, len(rules))
	buf := make([]byte, scanOverlap+scanWindow)
	newline := []byte{'\n'}
	kept, line := 0, 1 // line is the line that buf[0] is on
	for first := true; ; first = false {
		n, err := io.ReadFull(r, buf[kept:])
		data := buf[:kept+n]
		for i, rl := range rules {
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
				if on > last[i] {
					last[i] = on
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
		passed(line)
		kept = copy(buf, data[cut:])
	}
}

// scan reads the blobs back from the object store, so it covers exactly the bytes that would leave. It also
// fills in where each link points.
func (g *git) scan(ctx context.Context, files []entry) (hits hitList, err error) {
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
			hits.add(Hit{Rule: name, Path: f.path})
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := g.command(ctx, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(strings.Join(oids, "\n") + "\n")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return hits, err
	}
	if err := cmd.Start(); err != nil {
		return hits, err
	}
	if err := scanBatch(bufio.NewReader(stdout), oids, paths, links, &hits); err != nil {
		cancel()
		_ = cmd.Wait()
		return hits, err
	}
	if err := cmd.Wait(); err != nil {
		return hits, fmt.Errorf("git cat-file failed: %w", err)
	}
	for i, f := range files {
		if f.link {
			if buf := links[f.oid]; buf != nil {
				files[i].target = buf.String()
			}
		}
	}
	return hits, nil
}

// scanBatch scans the answer of git cat-file --batch for oids, and fails when any blob is missing or short.
// A blob that has a buffer in links is copied into it.
func scanBatch(r *bufio.Reader, oids []string, paths map[string][]string, links map[string]*bytes.Buffer, hits *hitList) error {
	for _, oid := range oids {
		header, err := r.ReadString('\n')
		fields := strings.Fields(header)
		if err != nil || len(fields) != 3 || fields[0] != oid || fields[1] != "blob" {
			return errors.New("git cat-file did not return a blob that was to be scanned")
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			return fmt.Errorf("git cat-file gave no size: %w", err)
		}
		rules := contentRules
		only := map[string]func(string) bool{} // the files that a rule for some names is for
		add := func(r rule, of func(string) bool) {
			if slices.ContainsFunc(paths[oid], of) {
				rules, only[r.name] = append(slices.Clip(rules), r), of
			}
		}
		add(npmToken, isNpmrc)
		var config *bytes.Buffer
		switch {
		case !slices.ContainsFunc(paths[oid], isConfigJSON):
		case size <= maxConfigJSON:
			config = &bytes.Buffer{}
		default:
			add(dockerLine, isInDocker)
		}
		body := &io.LimitedReader{R: r, N: size}
		var content io.Reader = body
		if b := links[oid]; b != nil {
			content = io.TeeReader(content, b)
		}
		if config != nil {
			content = io.TeeReader(content, config)
		}
		report := func(name string, line int) {
			for _, p := range paths[oid] {
				if of := only[name]; of == nil || of(p) {
					hits.add(Hit{Rule: name, Path: p, Line: line})
				}
			}
		}
		err = scanBlob(content, rules, report)
		if err != nil || body.N != 0 {
			return errors.Join(errors.New("git cat-file ended inside a blob"), err)
		}
		if config != nil {
			if err := scanConfig(config.Bytes(), paths[oid], hits); err != nil {
				return err
			}
		}
		if _, err := r.Discard(1); err != nil {
			return fmt.Errorf("git cat-file ended early: %w", err)
		}
	}
	return nil
}
