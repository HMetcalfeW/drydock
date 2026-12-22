package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	// githubAPIOrigin is the only host the size check contacts, with the commit check's client rules.
	githubAPIOrigin = "https://api.github.com"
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
	// since the owner of a repository can cause each of these.
	sizeUnknown sizeVerdict = iota
	sizeWithin
	sizeOver
	// sizeNotChecked is api.github.com's request limit on the list of files, which no repository owner causes:
	// the run goes on.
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

var failSizeUnknown = &workspaceFailure{"workspace_size_unknown", "api.github.com did not give a complete list of the files of that commit, or one of its .gitattributes files, so its size could not be checked; nothing was created or sent. A repository with very many files, a renamed one, api.github.com not answering or its request limit reached between these requests does this. A person decides whether to try again"}

func failTooLarge(mib int) *workspaceFailure {
	return &workspaceFailure{"workspace_too_large", fmt.Sprintf("the files of that commit are over the gateway's limit of %d MiB for one repository (orchestration.maxRepositoryMiB), or could be once checked out because of the repository's .gitattributes; nothing was created or sent", mib)}
}

// size asks GitHub for the tree of one commit and judges what a checkout of it can write against limit
// bytes, within sizeTimeout in all. No credential is ever sent, and only a validated owner, repository,
// commit and blob ID are put in a path.
func (c *commitChecker) size(ctx context.Context, owner, repo, commit string, limit int64) (sizeVerdict, sizeCause) {
	cause := sizeCause{op: opRepositorySize}
	if !ownerPattern.MatchString(owner) || !repoPattern.MatchString(repo) || !commitPattern.MatchString(commit) {
		cause.class = classRejected
		return sizeUnknown, cause
	}
	ctx, cancel := context.WithTimeout(ctx, c.sizeTimeout)
	defer cancel()
	resp, err := c.apiGet(ctx, "/repos/"+owner+"/"+repo+"/git/trees/"+commit+"?recursive=1", "application/vnd.github+json")
	if err != nil {
		cause.class = transportClass(err)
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
			return c.judgeCheckout(ctx, owner, repo, list, limit)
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

// apiGet is one anonymous request to api.github.com by the commit check's client rules, with the longer
// time a long list needs.
func (c *commitChecker) apiGet(ctx context.Context, pathAndQuery, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiOrigin+pathAndQuery, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "drydock-orchestration-filter")
	client := *c.client
	client.Timeout = c.sizeTimeout
	return client.Do(req)
}

// judgeCheckout judges a complete list whose files are within limit as listed. The .gitattributes files are
// read only when they could make a checkout pass the limit. Once that is known, one that cannot be read
// refuses, the request limit included: the owner of the repository can spend the requests with many files.
func (c *commitChecker) judgeCheckout(ctx context.Context, owner, repo string, list treeList, limit int64) (sizeVerdict, sizeCause) {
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
		content, cause := c.blob(ctx, owner, repo, file)
		if cause.class != "" {
			return sizeUnknown, cause
		}
		// Each once over all the files: a macro that one defines can be used in another.
		for _, word := range bytes.FieldsFunc(content, endsAttributeWord) {
			switch {
			case string(word) == "ident":
				ident = identGrowth
			case bytes.HasPrefix(word, []byte("working-tree-encoding=")):
				encoding = encodingGrowth
			}
		}
		if list.sum > limit/(ident*encoding) {
			return sizeOver, sizeCause{}
		}
	}
	return sizeWithin, sizeCause{}
}

// endsAttributeWord ends a word of a .gitattributes file wherever git can: at a blank, at a NUL, which ends
// git's line, and at a quote, since git reads an attribute that follows a quoted pattern with no blank.
func endsAttributeWord(r rune) bool { return strings.ContainsRune(" \t\r\n\"\x00", r) }

// blob reads one file by its ID. It must be exactly as long as listed. A cause with no class is success.
func (c *commitChecker) blob(ctx context.Context, owner, repo string, file treeBlob) ([]byte, sizeCause) {
	cause := sizeCause{op: opGitAttributes}
	resp, err := c.apiGet(ctx, "/repos/"+owner+"/"+repo+"/git/blobs/"+file.id, "application/vnd.github.raw+json")
	if err != nil {
		cause.class = transportClass(err)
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
	case int64(len(content)) != file.size:
		cause.class = classRejected
		return nil, cause
	}
	return content, sizeCause{}
}

// treeList is what a list of files says of a checkout.
type treeList struct {
	// sum is the files in disk blocks.
	sum int64
	// attributes are the distinct .gitattributes files, no more than one past what is read, so that they stay
	// few. long says that one is too long to read.
	attributes []treeBlob
	long       bool
}

type treeBlob struct {
	id   string
	size int64
}

// judgeTree reads a tree list as a stream, so the list is never held. Over the limit is final however the
// list goes on. Within it needs the whole list: truncated exactly false, a type on every entry, a size of
// zero or more on every file, an ID on every .gitattributes, and nothing after it. cutShort says that GitHub
// marks the list as truncated.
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
		if !commitPattern.MatchString(entry.SHA) {
			return sizeUnknown
		}
		into.long = into.long || *entry.Size > maxAttributeBytes
		if len(into.attributes) <= maxAttributeFiles &&
			!slices.ContainsFunc(into.attributes, func(f treeBlob) bool { return f.id == entry.SHA }) {
			into.attributes = append(into.attributes, treeBlob{id: entry.SHA, size: *entry.Size})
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

// sizeCache keeps whether a commit is over the limit. A commit never changes, so only complete answers are
// kept; the oldest goes when it is full. The zero value is ready to use.
type sizeCache struct {
	mu    sync.Mutex
	over  map[string]bool
	order []string
}

func (c *sizeCache) get(key string) (over, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	over, ok = c.over[key]
	return over, ok
}

func (c *sizeCache) put(key string, over bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.over[key]; !ok {
		if c.over == nil {
			c.over = map[string]bool{}
		}
		if len(c.order) == maxCachedSizes {
			delete(c.over, c.order[0])
			c.order = c.order[1:]
		}
		c.order = append(c.order, key)
	}
	c.over[key] = over
}

func sizeKey(in workspaceInput) string { return in.URL + "@" + in.Commit }

// checkSize returns the size_check of a repository that may be checked out, or the failure that refuses it.
// in is already validated.
func (r *runs) checkSize(ctx context.Context, in workspaceInput) (string, *workspaceFailure) {
	if over, ok := r.sizes.get(sizeKey(in)); ok {
		if over {
			return "", r.refuseTooLarge(ctx)
		}
		return sizeCheckWithin, nil
	}
	owner, repo, err := in.validate()
	if err != nil {
		return "", failSizeUnknown
	}
	verdict, cause := r.commits.size(ctx, owner, repo, in.Commit, int64(r.maxMiB)<<20)
	switch verdict {
	case sizeWithin:
		r.sizes.put(sizeKey(in), false)
		return sizeCheckWithin, nil
	case sizeOver:
		r.sizes.put(sizeKey(in), true)
		return "", r.refuseTooLarge(ctx)
	case sizeNotChecked:
		r.logSize(ctx, cause)
		return sizeCheckNotChecked, nil
	case sizeMissing:
		return "", failNotFound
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
