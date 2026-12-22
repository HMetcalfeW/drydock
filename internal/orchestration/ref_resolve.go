package orchestration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

const (
	maxRefBytes = 200
	// maxRefReply bounds the ls-refs answer. A name that is a prefix of many others (v1 of a repository with
	// a thousand v1.x tags) can exceed it and is then unresolved: the caller passes the commit instead.
	maxRefReply = 64 << 10
	headRef     = "HEAD"
)

// refPattern is kagent's own ref rule for a repository entry; refComponentOK adds the rest of it. The extra
// refusals of validRef keep a commit and a full ref name out: a commit goes in "commit", and only short
// names are resolved.
var (
	refPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	commitLikeHex  = regexp.MustCompile(`^(?:[0-9A-Fa-f]{40}|[0-9A-Fa-f]{64})$`)
	errRefNotValid = fmt.Errorf("%w: ref must be HEAD or the short name of a branch or tag, never a commit or a refs/ path", errWorkspaceInvalid)
)

// validRef reports whether ref is HEAD or a short branch or tag name in the closed grammar.
func validRef(ref string) bool {
	if ref == headRef {
		return true
	}
	if len(ref) > maxRefBytes || !refPattern.MatchString(ref) || commitLikeHex.MatchString(ref) ||
		strings.HasPrefix(ref, "refs/") || strings.Contains(ref, "..") {
		return false
	}
	for _, part := range strings.Split(ref, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// resolvedRef is what a receipt shows of a resolved name: the branch or tag, for the person approving.
type resolvedRef struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type refResolution struct {
	Commit string
	Ref    resolvedRef
}

// refOutcome is the verdict of a resolution. Only refResolved carries a commit.
type refOutcome int

const (
	// refUnresolved is any failure to get a trustworthy answer: it fails closed, since there is no commit to
	// bind without one.
	refUnresolved refOutcome = iota
	refResolved
	refNotFound
	refAmbiguous
)

// lsRef is one advertised ref.
type lsRef struct {
	name, oid, peeled, symref string
}

// resolve asks github.com, anonymously, which commit a branch, a tag or HEAD names: one protocol v2 ls-refs
// request on the commit check's client, origin and timeout. Inputs that are not the validated owner,
// repository and ref are never put in a path or a request.
func (c *commitChecker) resolve(ctx context.Context, owner, repo, ref string) (refResolution, refOutcome, lookupCause) {
	unresolved := func(cause lookupCause) (refResolution, refOutcome, lookupCause) {
		return refResolution{}, refUnresolved, cause
	}
	if !ownerPattern.MatchString(owner) || !repoPattern.MatchString(repo) || !validRef(ref) {
		return unresolved(lookupCause{class: classRejected})
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	trace := &lookupTrace{}
	req, err := http.NewRequestWithContext(trace.context(ctx), http.MethodPost, c.origin+"/"+owner+"/"+repo+".git/git-upload-pack",
		bytes.NewReader(lsRefsRequest(ref)))
	if err != nil {
		return unresolved(lookupCause{class: classRejected})
	}
	req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	req.Header.Set("Accept", "application/x-git-upload-pack-result")
	req.Header.Set("Git-Protocol", "version=2")
	req.Header.Set("User-Agent", "drydock-orchestration-filter")
	resp, err := c.client.Do(req)
	if err != nil {
		return unresolved(lookupCause{class: trace.class(err)})
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusNotFound:
		return refResolution{}, refNotFound, lookupCause{}
	case http.StatusOK:
	default:
		return unresolved(lookupCause{class: classStatus, status: resp.StatusCode})
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRefReply+1))
	switch {
	case err != nil:
		return unresolved(lookupCause{class: transportClass(err), status: resp.StatusCode})
	case len(data) > maxRefReply:
		return unresolved(lookupCause{class: classTooLarge, status: resp.StatusCode})
	}
	refs, ok := parseLsRefs(data)
	if !ok {
		return unresolved(lookupCause{class: classDecode, status: resp.StatusCode})
	}
	res, outcome := pickRef(ref, refs)
	if outcome == refUnresolved {
		return unresolved(lookupCause{class: classRejected, status: resp.StatusCode})
	}
	return res, outcome, lookupCause{}
}

// lsRefsRequest frames the v2 command. ref-prefix narrows the answer but also matches longer names, so
// pickRef keeps only an exact match.
func lsRefsRequest(ref string) []byte {
	var b bytes.Buffer
	pkt := func(s string) { fmt.Fprintf(&b, "%04x%s", len(s)+4, s) }
	pkt("command=ls-refs\n")
	b.WriteString("0001")
	pkt("peel\n")
	pkt("symrefs\n")
	if ref == headRef {
		pkt("ref-prefix HEAD\n")
	} else {
		pkt("ref-prefix refs/heads/" + ref + "\n")
		pkt("ref-prefix refs/tags/" + ref + "\n")
	}
	b.WriteString("0000")
	return b.Bytes()
}

// parseLsRefs reads pkt-lines up to the flush. Anything malformed anywhere (a length that lies, no flush, an
// id that is not 40 hex, an ERR line) is not a partial answer: it is no answer.
func parseLsRefs(data []byte) ([]lsRef, bool) {
	var refs []lsRef
	for off := 0; ; {
		if len(data)-off < 4 {
			return nil, false
		}
		n, err := strconv.ParseUint(string(data[off:off+4]), 16, 16)
		if err != nil {
			return nil, false
		}
		if n == 0 {
			return refs, true
		}
		if n < 5 || off+int(n) > len(data) {
			return nil, false
		}
		ref, ok := parseLsRefLine(strings.TrimSuffix(string(data[off+4:off+int(n)]), "\n"))
		if !ok {
			return nil, false
		}
		refs = append(refs, ref)
		off += int(n)
	}
}

func parseLsRefLine(line string) (lsRef, bool) {
	fields := strings.Split(line, " ")
	if len(fields) < 2 || !commitPattern.MatchString(fields[0]) || fields[1] == "" {
		return lsRef{}, false
	}
	ref := lsRef{oid: fields[0], name: fields[1]}
	for _, attr := range fields[2:] {
		switch key, val, _ := strings.Cut(attr, ":"); key {
		case "peeled":
			if !commitPattern.MatchString(val) {
				return lsRef{}, false
			}
			ref.peeled = val
		case "symref-target":
			ref.symref = val
		}
	}
	return ref, true
}

// pickRef chooses the exact match. A name that is both a branch and a tag is ambiguous: git would prefer the
// tag, and the person would approve a commit they did not expect.
func pickRef(ref string, refs []lsRef) (refResolution, refOutcome) {
	if ref == headRef {
		return pickHead(refs)
	}
	var branch, tag *lsRef
	for i := range refs {
		var slot **lsRef
		switch refs[i].name {
		case "refs/heads/" + ref:
			slot = &branch
		case "refs/tags/" + ref:
			slot = &tag
		default:
			continue
		}
		if *slot != nil {
			return refResolution{}, refUnresolved
		}
		*slot = &refs[i]
	}
	switch {
	case branch != nil && tag != nil:
		return refResolution{}, refAmbiguous
	case branch != nil:
		return refResolution{Commit: branch.oid, Ref: resolvedRef{Name: ref, Type: "branch"}}, refResolved
	case tag != nil:
		// An annotated tag's own id is the tag object; the commit is what it peels to.
		commit := tag.peeled
		if commit == "" {
			commit = tag.oid
		}
		return refResolution{Commit: commit, Ref: resolvedRef{Name: ref, Type: "tag"}}, refResolved
	}
	return refResolution{}, refNotFound
}

// pickHead resolves HEAD to the default branch: the commit it advertises, and the branch its symref names.
func pickHead(refs []lsRef) (refResolution, refOutcome) {
	var head *lsRef
	for i := range refs {
		if refs[i].name != headRef {
			continue
		}
		if head != nil {
			return refResolution{}, refUnresolved
		}
		head = &refs[i]
	}
	if head == nil {
		return refResolution{}, refNotFound
	}
	branch, ok := strings.CutPrefix(head.symref, "refs/heads/")
	if !ok || len(branch) > maxRefBytes || !refPattern.MatchString(branch) {
		return refResolution{}, refUnresolved
	}
	return refResolution{Commit: head.oid, Ref: resolvedRef{Name: branch, Type: "branch"}}, refResolved
}
