package patch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	beginBlock = "-----BEGIN DRYDOCK PATCH-----\n"
	endBlock   = "-----END DRYDOCK PATCH-----"
)

// blockHeader follows the first line of a block. A first line followed by anything else starts none: the
// sandbox may well print the words, as when it shows the source of what writes them.
var blockHeader = regexp.MustCompile(`^base ([0-9a-f]{40})\nbytes (0|[1-9][0-9]{0,9})\nsha256 ([0-9a-f]{64})\n\n`)

var (
	errNoBlock   = errors.New("no patch block in a shell result that succeeded")
	errTwoBlocks = errors.New("more than one patch block in the task")
	errNoEnd     = errors.New("the patch has no end marker")
	errSum       = errors.New("sha256 does not match")
	errOverMax   = errors.New("the patch is over --max-kib")
)

// block is one framed patch as printed. Two are the same when every field is.
type block struct {
	base, sum, body string
	size            int
	whole           bool // size bytes arrived and the end marker's line follows them
}

// Patch returns the one patch the shell tool printed, once it is against commit, is whole, hashes to what its
// header says and is at most maxBytes long.
func (r *Record) Patch(commit string, maxBytes int) ([]byte, error) {
	b, err := r.block()
	if err != nil {
		return nil, err
	}
	switch sum := sha256.Sum256([]byte(b.body)); {
	case b.base != commit:
		return nil, fmt.Errorf("base is %s, not the commit you gave", b.base)
	case !b.whole && len(b.body) == b.size:
		return nil, errNoEnd
	case !b.whole:
		return nil, fmt.Errorf("the patch is %d bytes, not the %d its header says", len(b.body), b.size)
	case hex.EncodeToString(sum[:]) != b.sum:
		return nil, errSum
	case b.size > maxBytes:
		return nil, errOverMax
	}
	return []byte(b.body), nil
}

// block finds the one block in the results. Copies that are the same byte for byte count once.
func (r *Record) block() (block, error) {
	var found []block
	for _, text := range r.results {
		for at := 0; ; {
			i := strings.Index(text[at:], beginBlock)
			if i < 0 {
				break
			}
			start := at + i
			at = start + len(beginBlock)
			if start > 0 && text[start-1] != '\n' {
				continue
			}
			m := blockHeader.FindStringSubmatch(text[at:])
			if m == nil {
				continue
			}
			size, err := strconv.Atoi(m[2])
			if err != nil {
				continue
			}
			rest := text[at+len(m[0]):]
			b := block{base: m[1], sum: m[3], size: size}
			// The length frames the patch, so a line of it that reads like the end marker does not cut it.
			if size <= len(rest) && atEnd(rest[size:]) {
				b.body, b.whole = rest[:size], true
				at += len(m[0]) + size
			} else {
				b.body = beforeEnd(rest)
			}
			if len(found) == 0 {
				found = append(found, b)
			} else if found[0] != b {
				// Two are enough, and stopping here bounds the work on a result full of broken blocks.
				return block{}, errTwoBlocks
			}
		}
	}
	if len(found) == 0 {
		return block{}, errNoBlock
	}
	return found[0], nil
}

// atEnd reports whether s begins with the end marker, alone on its line.
func atEnd(s string) bool {
	after, ok := strings.CutPrefix(s, endBlock)
	return ok && (after == "" || after[0] == '\n')
}

// beforeEnd is what comes before the first end marker at the start of a line, or all of rest with none.
func beforeEnd(rest string) string {
	if strings.HasPrefix(rest, endBlock) {
		return ""
	}
	if i := strings.Index(rest, "\n"+endBlock); i >= 0 {
		return rest[:i+1]
	}
	return rest
}
