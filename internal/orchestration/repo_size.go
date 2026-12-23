package orchestration

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // Git names a blob by its SHA-1; the size check compares with that name.
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

// The size check refuses a repository that is too large for the node's disk before anything is created for
// it. It is not a disk quota: it sums the sizes of the files of one commit, as GitHub lists them, and
// multiplies that sum where the commit's .gitattributes make a checkout write more.
const (
	// githubAPIOrigin and githubRawOrigin are the only hosts the size check contacts, with the commit check's
	// client rules. The first gives the list of files: one request a check, of 60 an hour for an address. The
	// second gives the .gitattributes files and takes none of those.
	githubAPIOrigin = "https://api.github.com"
	githubRawOrigin = "https://raw.githubusercontent.com"
	// defaultMaxRepositoryMiB and maxRepositoryMiBCeiling are the default and the bound of the chart's
	// orchestration.maxRepositoryMiB.
	defaultMaxRepositoryMiB = 250
	maxRepositoryMiBCeiling = 102400
	repoSizeTimeout         = 10 * time.Second
	maxRepoSizeReply        = 32 << 20
	diskBlock               = 4096
	maxCachedSizes          = 256

	attributesName = ".gitattributes"
	// No more than maxAttributeFiles distinct .gitattributes files, none over maxAttributeBytes, are read.
	maxAttributeFiles = 16
	maxAttributeBytes = 64 << 10
	maxAttributePath  = 4096
	// By how much a checkout can grow: ident makes `$Id$` (4 bytes) into 47, and
	// working-tree-encoding=UTF-32 writes four bytes for one.
	identGrowth    = 12
	encodingGrowth = 4
	maxGrowth      = identGrowth * encodingGrowth

	// The requests of a size check, as a log line names them.
	opRepositorySize = "repository_size"
	opGitAttributes  = "gitattributes"
)

// sizeVerdict is the answer to "are the files of this commit within the limit?".
type sizeVerdict int

const (
	// sizeUnknown is anything that is neither a complete answer nor the request limit. The run is refused,
	// since the owner of a repository can bring these about.
	sizeUnknown sizeVerdict = iota
	sizeWithin
	sizeOver
	// sizeNotChecked is api.github.com's request limit on the list of files. How soon it is reached depends on
	// how many commits callers ask about, one request each, not on what a repository holds: the run goes on,
	// unless the commit could not be judged before (stateUnjudged).
	sizeNotChecked
	// sizeMissing is a 404 or a 422: the repository or the commit is not served.
	sizeMissing
)

// sizeCause says, for the log alone, which request of a size check did not give an answer, and how.
type sizeCause struct {
	op, class string
	status    int
}

// The values of a receipt's size_check.
const (
	sizeCheckWithin     = "within_limit"
	sizeCheckNotChecked = "not_checked"
)

var failSizeUnknown = &workspaceFailure{"workspace_size_unknown", "api.github.com did not give a complete list of the files of that commit, or raw.githubusercontent.com did not give one of its .gitattributes files, so its size could not be checked; nothing was created or sent. A repository with very many files, a renamed one, or one of these hosts not answering or limiting requests does this. A person decides whether to try again"}

func failTooLarge(mib int) *workspaceFailure {
	return &workspaceFailure{"workspace_too_large", fmt.Sprintf("the files of that commit are over the gateway's limit of %d MiB for one repository (orchestration.maxRepositoryMiB), or could be once checked out because of the repository's .gitattributes; nothing was created or sent", mib)}
}

// size asks GitHub for the tree of one commit and judges what a checkout of it can write against limit
// bytes, within sizeTimeout in all. No credential is ever sent. Only a validated owner, repository and commit
// are put in a path, and after them the listed path of a .gitattributes, escaped.
func (c *commitChecker) size(ctx context.Context, owner, repo, commit string, limit int64) (sizeVerdict, sizeCause) {
	cause := sizeCause{op: opRepositorySize}
	if !ownerPattern.MatchString(owner) || !repoPattern.MatchString(repo) || !commitPattern.MatchString(commit) {
		cause.class = classRejected
		return sizeUnknown, cause
	}
	ctx, cancel := context.WithTimeout(ctx, c.sizeTimeout)
	defer cancel()
	resp, class := c.sizeGet(ctx, c.apiOrigin+"/repos/"+owner+"/"+repo+"/git/trees/"+commit+"?recursive=1", "application/vnd.github+json")
	if class != "" {
		cause.class = class
		return sizeUnknown, cause
	}
	defer func() { _ = resp.Body.Close() }()
	cause.status = resp.StatusCode
	switch resp.StatusCode {
	case http.StatusOK:
		seen := &exchange{}
		body := &io.LimitedReader{R: &notingBody{ReadCloser: resp.Body, seen: seen, status: resp.StatusCode}, N: maxRepoSizeReply}
		var list treeList
		verdict, cutShort := judgeTree(body, limit, &list)
		if verdict == sizeWithin {
			return c.judgeCheckout(ctx, owner, repo, commit, list, limit)
		}
		failedRead, _ := seen.take()
		switch {
		case verdict == sizeOver:
		case cutShort:
			cause.class = classListCutShort
		case ctx.Err() != nil:
			// The connection is closed under a read when the time is up, which reads as any lost one.
			cause.class = classTimeout
		case failedRead != "":
			cause.class = failedRead
		case body.N == 0:
			cause.class = classTooLarge
		default:
			cause.class = classDecode
		}
		return verdict, cause
	case http.StatusNotFound, http.StatusUnprocessableEntity:
		return sizeMissing, cause
	case http.StatusForbidden, http.StatusTooManyRequests:
		if resp.Header.Get("X-Ratelimit-Remaining") == "0" {
			cause.class = classSizeNotChecked
			return sizeNotChecked, cause
		}
	}
	cause.class = classStatus
	return sizeUnknown, cause
}

// sizeGet is one anonymous request of a size check by the commit check's client rules, with the longer time
// a long list needs. With no reply there is no response, and the class says why.
func (c *commitChecker) sizeGet(ctx context.Context, target, accept string) (*http.Response, string) {
	trace := &lookupTrace{}
	req, err := http.NewRequestWithContext(trace.context(ctx), http.MethodGet, target, nil)
	if err != nil {
		return nil, transportClass(err)
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "drydock-orchestration-filter")
	client := *c.client
	client.Timeout = c.sizeTimeout
	resp, err := client.Do(req)
	if err != nil {
		return nil, trace.class(err)
	}
	return resp, ""
}

// judgeCheckout judges a complete list whose files are within limit as listed. The .gitattributes files are
// read only when they could make a checkout pass the limit. Once that is known, one that cannot be read
// refuses, whatever the reason, a request limit included.
func (c *commitChecker) judgeCheckout(ctx context.Context, owner, repo, commit string, list treeList, limit int64) (sizeVerdict, sizeCause) {
	// Divisions, so that no product overflows.
	if len(list.attributes) == 0 || list.sum <= limit/maxGrowth {
		return sizeWithin, sizeCause{}
	}
	// Too many or too long to read: they are taken to set both.
	if list.long || len(list.attributes) > maxAttributeFiles {
		return sizeOver, sizeCause{}
	}
	ident, encoding := int64(1), int64(1)
	for _, file := range list.attributes {
		content, cause := c.rawFile(ctx, owner, repo, commit, file)
		if cause.class != "" {
			return sizeUnknown, cause
		}
		// Each once over all the files: a macro that one defines can be used in another.
		for line := range bytes.SplitSeq(content, []byte("\n")) {
			// A comment to git, whose blanks these are.
			if bytes.HasPrefix(bytes.TrimLeft(line, " \t\r"), []byte("#")) {
				continue
			}
			for _, word := range bytes.FieldsFunc(line, endsAttributeWord) {
				switch {
				case string(word) == "ident":
					ident = identGrowth
				case bytes.HasPrefix(word, []byte("working-tree-encoding=")):
					encoding = encodingGrowth
				}
			}
		}
		if list.sum > limit/(ident*encoding) {
			return sizeOver, sizeCause{}
		}
	}
	return sizeWithin, sizeCause{}
}

// endsAttributeWord ends a word of a line of a .gitattributes file wherever git can: at a blank, at a NUL,
// which ends what git reads, and at a quote, since git reads an attribute that follows a quoted pattern with no
// blank.
func endsAttributeWord(r rune) bool { return strings.ContainsRune(" \t\r\"\x00", r) }

// rawFile reads one file of the commit. Its path is the repository's own, so the reply is taken only when it is
// the listed blob: exactly as long, and with its ID. A path that is escaped or normalised wrongly therefore
// refuses too. A cause with no class is success.
func (c *commitChecker) rawFile(ctx context.Context, owner, repo, commit string, file treeBlob) ([]byte, sizeCause) {
	cause := sizeCause{op: opGitAttributes}
	segments := strings.Split(file.path, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	resp, class := c.sizeGet(ctx, c.rawOrigin+"/"+owner+"/"+repo+"/"+commit+"/"+strings.Join(segments, "/"), "*/*")
	if class != "" {
		cause.class = class
		return nil, cause
	}
	defer func() { _ = resp.Body.Close() }()
	cause.status = resp.StatusCode
	if resp.StatusCode != http.StatusOK {
		cause.class = classStatus
		return nil, cause
	}
	content, err := io.ReadAll(io.LimitReader(resp.Body, file.size+1))
	switch {
	case err != nil:
		cause.class = transportClass(err)
		return nil, cause
	case int64(len(content)) != file.size || gitBlobID(content) != file.id:
		cause.class = classRejected
		return nil, cause
	}
	return content, sizeCause{}
}

// gitBlobID is the ID git gives a file of this content.
func gitBlobID(content []byte) string {
	h := sha1.New() //nolint:gosec // Git names a blob by its SHA-1.
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(content))
	_, _ = h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

// treeList is what a list of files says of a checkout.
type treeList struct {
	// sum is the files in disk blocks.
	sum int64
	// attributes are the distinct .gitattributes files, one path for each ID and no more than one past what is
	// read, so that they stay few. long says that one is too long to read.
	attributes []treeBlob
	long       bool
}

type treeBlob struct {
	id, path string
	size     int64
}

// judgeTree reads a tree list as a stream, so the list is never held. Over the limit is final however the
// list goes on. Within it needs the whole list: truncated exactly false, a type on every entry, a size of
// zero or more on every file, an ID and a path of no more than maxAttributePath bytes on every .gitattributes,
// and nothing after it. cutShort says that GitHub marks the list as truncated.
func judgeTree(body io.Reader, limit int64, into *treeList) (verdict sizeVerdict, cutShort bool) {
	dec := json.NewDecoder(body)
	if !nextIs(dec, '{') {
		return sizeUnknown, false
	}
	listed, complete := false, false
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return sizeUnknown, false
		}
		switch key {
		case "tree":
			if listed || !nextIs(dec, '[') {
				return sizeUnknown, false
			}
			if verdict := judgeEntries(dec, limit, into); verdict != sizeWithin {
				return verdict, false
			}
			listed = true
		case "truncated":
			var truncated *bool
			if dec.Decode(&truncated) != nil || truncated == nil {
				return sizeUnknown, false
			}
			if *truncated {
				return sizeUnknown, true
			}
			complete = true
		default:
			var skip json.RawMessage
			if dec.Decode(&skip) != nil {
				return sizeUnknown, false
			}
		}
	}
	if !nextIs(dec, '}') || !listed || !complete {
		return sizeUnknown, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return sizeUnknown, false
	}
	return sizeWithin, false
}

// judgeEntries sums the files (blobs) of the tree array, each rounded up to disk blocks, notes the
// .gitattributes files among them and reads the closing bracket.
func judgeEntries(dec *json.Decoder, limit int64, into *treeList) sizeVerdict {
	for dec.More() {
		var entry struct {
			Type string `json:"type"`
			Path string `json:"path"`
			SHA  string `json:"sha"`
			Size *int64 `json:"size"`
		}
		if dec.Decode(&entry) != nil || entry.Type == "" {
			return sizeUnknown
		}
		if entry.Type != "blob" {
			continue
		}
		if entry.Size == nil || *entry.Size < 0 {
			return sizeUnknown
		}
		// The first comparison keeps the rounding and the sum from overflowing.
		if *entry.Size > limit {
			return sizeOver
		}
		if into.sum += (*entry.Size + diskBlock - 1) / diskBlock * diskBlock; into.sum > limit {
			return sizeOver
		}
		if path.Base(entry.Path) != attributesName {
			continue
		}
		if !commitPattern.MatchString(entry.SHA) || len(entry.Path) > maxAttributePath {
			return sizeUnknown
		}
		into.long = into.long || *entry.Size > maxAttributeBytes
		if len(into.attributes) <= maxAttributeFiles &&
			!slices.ContainsFunc(into.attributes, func(f treeBlob) bool { return f.id == entry.SHA }) {
			into.attributes = append(into.attributes, treeBlob{id: entry.SHA, path: entry.Path, size: *entry.Size})
		}
	}
	if !nextIs(dec, ']') {
		return sizeUnknown
	}
	return sizeWithin
}

func nextIs(dec *json.Decoder, want json.Delim) bool {
	token, err := dec.Token()
	return err == nil && token == want
}

// sizeState is what is kept of a commit's size. The zero value is nothing.
type sizeState int

const (
	// stateUnjudged is a commit whose list GitHub cut short, or of which a .gitattributes could not be read. It
	// answers nothing by itself.
	stateUnjudged sizeState = iota + 1
	stateWithin
	stateOver
)

// sizeCache keeps what is known of a commit. A commit never changes, so a complete answer stands; the oldest
// goes when it is full. The zero value is ready to use.
type sizeCache struct {
	mu    sync.Mutex
	state map[string]sizeState
	order []string
}

func (c *sizeCache) get(key string) sizeState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state[key]
}

// put keeps state. stateUnjudged never takes the place of a complete answer.
func (c *sizeCache) put(key string, state sizeState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state[key] == 0 {
		if c.state == nil {
			c.state = map[string]sizeState{}
		}
		if len(c.order) == maxCachedSizes {
			delete(c.state, c.order[0])
			c.order = c.order[1:]
		}
		c.order = append(c.order, key)
	} else if state == stateUnjudged {
		return
	}
	c.state[key] = state
}

func sizeKey(in workspaceInput) string { return in.URL + "@" + in.Commit }

// checkSize returns the size_check of a repository that may be checked out, or the failure that refuses it.
// in is already validated. The size check is anonymous, so a listed private repository is not checked.
func (r *runs) checkSize(ctx context.Context, in workspaceInput) (string, *workspaceFailure) {
	if r.isSnapshot(in.URL) {
		return sizeCheckWithin, nil // The store bounded it when it was uploaded.
	}
	if r.secretFor(in.URL) != "" {
		return sizeCheckNotChecked, nil
	}
	key := sizeKey(in)
	switch r.sizes.get(key) {
	case stateWithin:
		return sizeCheckWithin, nil
	case stateOver:
		return "", r.refuseTooLarge(ctx)
	}
	owner, repo, err := in.validate()
	if err != nil {
		return "", failSizeUnknown
	}
	verdict, cause := r.commits.size(ctx, owner, repo, in.Commit, int64(r.maxMiB)<<20)
	switch verdict {
	case sizeWithin:
		r.sizes.put(key, stateWithin)
		return sizeCheckWithin, nil
	case sizeOver:
		r.sizes.put(key, stateOver)
		return "", r.refuseTooLarge(ctx)
	case sizeNotChecked:
		if r.sizes.get(key) != stateUnjudged {
			r.logSize(ctx, cause)
			return sizeCheckNotChecked, nil
		}
		// This commit was asked about before and could not be judged, so the run does not go on.
		cause.class = classStatus
	case sizeMissing:
		return "", failNotFound
	case sizeUnknown:
		// A cut list is the commit's own and stays so. Any other failure of the list says nothing of it.
		if cause.op == opGitAttributes || cause.class == classListCutShort {
			r.sizes.put(key, stateUnjudged)
		}
	}
	r.logSize(ctx, cause)
	return "", failSizeUnknown
}

func (r *runs) refuseTooLarge(ctx context.Context) *workspaceFailure {
	r.logSize(ctx, sizeCause{op: opRepositorySize, class: classSizeOverLimit})
	return failTooLarge(r.maxMiB)
}

// logSize writes the one line of a size check that refuses or does not check. It names no repository.
func (r *runs) logSize(ctx context.Context, cause sizeCause) {
	writeFailure(ctx, r.logger, "checkSize", cause.op, cause.class, cause.status)
}
