package secretrules

import (
	"bytes"
	"encoding/base64"
	"regexp"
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

const (
	// headerSpan is the length of the longest header that PrivateKeyHeader matches: its first words, the 64
	// characters it takes before PRIVATE KEY, and the last words and dashes.
	headerSpan = len("-----BEGIN ") + 64 + len("PRIVATE KEY-----")
	// step is how much text is gathered before it is judged, so that a byte is read only a few times however
	// small the pieces written are.
	step = 4 << 10
	// wholeBegin is how much of encodedBegin makes whole groups of four.
	wholeBegin = len(encodedBegin) / 4 * 4
)

// EncodedKeys finds private keys in base64 text that starts at a PEM header, whether the key's header is the
// first one or a later one in the same value. Text is written to it in pieces of any size, and Close judges
// what is left. Spacing and line breaks are removed first. Each value ends where the next one starts, so no
// two overlap and a value that follows another is decoded from its own start. A value is decoded as it is
// read and only the end of what was decoded is kept, so the memory held does not grow with the input or with
// the length of a value.
type EncodedKeys struct {
	report func(line int)

	text     []byte // step bytes, of which the first held are not yet judged, with their spacing removed
	held     int
	offset   int         // how much of the text came before them
	breaks   []lineBreak // where lines ended, in order
	line     int         // the line that the held text starts on
	start    int         // the line that the value being read starts on, or 0 between values
	decoded  []byte      // the end of what was decoded of that value, where a header may be cut
	found    bool        // whether that value holds a key header
	reported int         // the last line reported: they only go up
}

// lineBreak is count line breaks with no text between them, before the byte at offset at.
type lineBreak struct{ at, count int }

// spacing is what is removed before the input is judged.
var spacing = [256]bool{' ': true, '\t': true, '\n': true, '\v': true, '\f': true, '\r': true}

// NewEncodedKeys returns a scanner that calls report once for each line that a value with a private key
// starts on.
func NewEncodedKeys(report func(line int)) *EncodedKeys {
	return &EncodedKeys{report: report, text: make([]byte, step), line: 1}
}

// EncodedPrivateKey reports whether data holds such a value.
func EncodedPrivateKey(data []byte) bool {
	found := false
	e := NewEncodedKeys(func(int) { found = true })
	_, _ = e.Write(bytes.Join(bytes.Fields(data), nil))
	e.Close()
	return found
}

// Write takes the next piece of the input. It never fails.
func (e *EncodedKeys) Write(p []byte) (int, error) {
	// Filled by index, not by append: a large file passes through here byte by byte.
	for _, c := range p {
		if !spacing[c] {
			e.text[e.held] = c
			e.held++
			if e.held == step {
				e.judge(false)
			}
		} else if c == '\n' {
			e.breakLine(e.offset + e.held)
		}
	}
	return len(p), nil
}

func (e *EncodedKeys) breakLine(at int) {
	if last := len(e.breaks) - 1; last >= 0 && e.breaks[last].at == at {
		e.breaks[last].count++
		return
	}
	e.breaks = append(e.breaks, lineBreak{at: at, count: 1})
}

// Close judges the text that is still held, and the value that the input ended in.
func (e *EncodedKeys) Close() { e.judge(true) }

// From is the first line that a report still to come can name.
func (e *EncodedKeys) From() int {
	if e.start != 0 {
		return e.start
	}
	return e.line
}

// judge reads the text that is held and keeps only what more input may change the meaning of: the bytes that
// the next value's start may begin in, and a group of four that is not whole. last says that no more input
// follows.
func (e *EncodedKeys) judge(last bool) {
	begin, text := []byte(encodedBegin), e.text[:e.held]
	at := 0
	for {
		if e.start == 0 {
			next := bytes.Index(text[at:], begin)
			if next < 0 {
				// The last bytes may be the first of a start.
				at = max(at, len(text)-len(begin)+1)
				break
			}
			at += next
			e.advance(at)
			// The value is decoded in groups of four from its start, so the last bytes of encodedBegin go
			// with what follows them.
			e.start, e.found, e.decoded = e.line, false, e.decoded[:0]
			e.decode(begin[:wholeBegin])
			at += wholeBegin
		}
		rest := text[at:]
		// The next value ends this one. Looked for first, so that no byte is read over and over.
		end := bytes.Index(rest, begin)
		ended := end >= 0
		if !ended {
			end = len(rest)
		}
		n := base64Prefix(rest[:end])
		if !ended && n == len(rest) && !last {
			whole := max(n-len(begin)+1, 0) / 4 * 4
			e.decode(rest[:whole])
			at += whole
			break
		}
		e.decode(rest[:n])
		e.endValue()
		at += n
	}
	e.advance(at)
	e.offset += at
	e.held = copy(e.text, text[at:])
}

// decode decodes the next text of the value, searches it and keeps the bytes that a header which is cut there
// may have started in. Text that is not a whole group of four ends the value: it is decoded as far as it goes.
func (e *EncodedKeys) decode(text []byte) {
	e.decoded, _ = base64.RawStdEncoding.AppendDecode(e.decoded, text)
	e.found = e.found || keyHeader.Match(e.decoded)
	e.decoded = e.decoded[:copy(e.decoded, e.decoded[max(len(e.decoded)-headerSpan+1, 0):])]
}

func (e *EncodedKeys) endValue() {
	if e.found && e.start != e.reported {
		e.reported = e.start
		e.report(e.start)
	}
	e.start = 0
}

// advance counts the lines that ended before the byte at i of the held text.
func (e *EncodedKeys) advance(i int) {
	ended := 0
	for ; ended < len(e.breaks) && e.breaks[ended].at <= e.offset+i; ended++ {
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
