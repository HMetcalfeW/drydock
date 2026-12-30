package secretrules

import (
	"bytes"
	"encoding/base64"
	"math"
	"regexp"
	"slices"
)

// PrivateKeyHeader is the pattern of the headers that open a private key.
const PrivateKeyHeader = `-----BEGIN (?:PGP (?:PRIVATE|SECRET) KEY BLOCK|[A-Za-z0-9 _-]{0,64}PRIVATE KEY)-----`

// embeddedKey matches a private key header anywhere that key-like text follows, as in a key kept in a JSON,
// YAML or source string or in a comment. RE2 matches in linear time, however many headers a file holds.
var embeddedKey = regexp.MustCompile(PrivateKeyHeader +
	// Spacing, quotes, concatenation, comment marks and margins may stand before the key.
	`(?:[\s"'+,#*;>|` + "`" + `-]|//` +
	// An escaped line break or tab is taken whole, so that none of its letters counts as key text.
	`|\\+(?:[nrt]|\r?\n|(?i:u000|x0)[9aAdD])` +
	// So are a string prefix, as before Python bytes, and a join between quoted parts, as in PHP.
	`|(?i:[rbuf]{1,2})["']|["']\s*\.\s*["'])*` +
	`(?:[A-Za-z0-9+/]{20}|(?:Proc-Type|DEK-Info|Version|Comment|Hash|Charset):)`)

var keyHeader = regexp.MustCompile(PrivateKeyHeader)

// EmbeddedPrivateKey reports whether data holds a private key header that key-like text follows.
func EmbeddedPrivateKey(data []byte) bool { return embeddedKey.Match(data) }

// encodedBegin is how the base64 form of a PEM header starts, as in a Kubernetes Secret or a kubeconfig.
const encodedBegin = "LS0tLS1CRUdJTi"

// The bounds of NewEncodedKeys.
const (
	// MaxEncodedBytes is how much of one base64 value is decoded, counted after its first characters. A
	// private key header further on in a longer value is not seen.
	MaxEncodedBytes = 64 << 10
	// MaxEncodedValues is how many values are decoded from one input. The next one is reported without
	// being decoded, and nothing after it is read.
	MaxEncodedValues = 4096
)

// EncodedKeys finds private keys in base64 text that starts at a PEM header, whether the key's header is the
// first one or a later one in the same value. Text is written to it in pieces of any size, and Close judges
// what is left. Spacing and line breaks are removed first. Each value ends where the next one starts, so no
// two overlap and a value that follows another is decoded from its own start. Beside the piece being written
// it holds no more than one value's bound of text and one count of line breaks for each byte of it.
type EncodedKeys struct {
	report              func(line int)
	maxBytes, maxValues int

	text     []byte      // what is not yet judged, with its spacing removed
	offset   int         // how much was dropped before text
	breaks   []lineBreak // where lines ended, in order
	line     int         // the line that text starts on
	values   int
	reported int // the last line reported: they only go up
	full     bool
}

// lineBreak is count line breaks with no text between them, before the byte at offset at.
type lineBreak struct{ at, count int }

// spacing is what is removed before the input is judged.
var spacing = [256]bool{' ': true, '\t': true, '\n': true, '\v': true, '\f': true, '\r': true}

// NewEncodedKeys returns a scanner that calls report once for each line that a value with a private key
// starts on, and for the value after the last of MaxEncodedValues.
func NewEncodedKeys(report func(line int)) *EncodedKeys {
	return &EncodedKeys{report: report, maxBytes: MaxEncodedBytes, maxValues: MaxEncodedValues, line: 1}
}

// EncodedPrivateKey reports whether data holds such a value. It sets no bound: the caller bounds the size of
// data.
func EncodedPrivateKey(data []byte) bool {
	found := false
	e := &EncodedKeys{report: func(int) { found = true }, maxBytes: math.MaxInt, maxValues: math.MaxInt, line: 1}
	_, _ = e.Write(bytes.Join(bytes.Fields(data), nil))
	e.Close()
	return found
}

// Write takes the next piece of the input. It never fails.
func (e *EncodedKeys) Write(p []byte) (int, error) {
	if e.full {
		return len(p), nil
	}
	// Filled by index, not by append: a large file passes through here byte by byte.
	held := len(e.text)
	text := slices.Grow(e.text, len(p))[:held+len(p)]
	for _, c := range p {
		if !spacing[c] {
			text[held] = c
			held++
		} else if c == '\n' {
			e.breakLine(e.offset + held)
		}
	}
	e.text = text[:held]
	e.judge(false)
	return len(p), nil
}

func (e *EncodedKeys) breakLine(at int) {
	if last := len(e.breaks) - 1; last >= 0 && e.breaks[last].at == at {
		e.breaks[last].count++
		return
	}
	e.breaks = append(e.breaks, lineBreak{at: at, count: 1})
}

// Close judges the value that the input ended in.
func (e *EncodedKeys) Close() { e.judge(true) }

// judge decodes each value that has ended, or reached its bound, and drops the text that no value can start
// in. last says that no more input follows.
func (e *EncodedKeys) judge(last bool) {
	begin := []byte(encodedBegin)
	for !e.full {
		at := bytes.Index(e.text, begin)
		if at < 0 {
			e.drop(len(e.text) - len(begin) + 1)
			return
		}
		e.drop(at)
		rest := e.text[len(begin):]
		end := min(len(rest), e.maxBytes)
		// The next value ends this one. Looked for first, so that no byte is read over and over.
		if next := bytes.Index(rest[:min(len(rest), end+len(begin)-1)], begin); next >= 0 {
			end = min(end, next)
		}
		n := base64Prefix(rest[:end])
		if !last && n == len(rest) && n < e.maxBytes {
			return
		}
		e.judgeValue(rest[:n])
		// The next value may start inside the last bytes of this one, where the bound cut it.
		e.drop(n + 1)
	}
}

func (e *EncodedKeys) judgeValue(rest []byte) {
	e.values++
	found := e.values > e.maxValues
	if found {
		e.full = true
	} else {
		// A value cut inside a group of four still decodes up to the cut.
		decoded, _ := base64.RawStdEncoding.DecodeString(encodedBegin + string(rest))
		found = keyHeader.Match(decoded)
	}
	if found && e.line != e.reported {
		e.reported = e.line
		e.report(e.line)
	}
}

// drop removes the first n bytes of the text that is held, and counts the lines that ended in them.
func (e *EncodedKeys) drop(n int) {
	if n <= 0 {
		return
	}
	e.offset += n
	e.text = e.text[n:]
	ended := 0
	for ; ended < len(e.breaks) && e.breaks[ended].at <= e.offset; ended++ {
		e.line += e.breaks[ended].count
	}
	e.breaks = e.breaks[ended:]
}

func base64Prefix(data []byte) int {
	for i, c := range data {
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '+', c == '/':
		default:
			return i
		}
	}
	return len(data)
}
