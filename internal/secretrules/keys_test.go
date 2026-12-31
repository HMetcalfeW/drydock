package secretrules

import (
	"encoding/base64"
	"fmt"
	"io"
	"regexp/syntax"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Headers are joined at run time, and encoded at run time, so that the tree holds nothing shaped like a key.
const (
	header      = "-----BEGIN " + "PRIVATE KEY-----"
	certificate = "-----BEGIN " + "CERTIFICATE-----"
	body        = "NOTAKEYNOTAKEYNOTAKEYNOTAKEY"
)

func encoded(text string) string { return base64.StdEncoding.EncodeToString([]byte(text)) }

func key() string  { return encoded(header + "\n" + body + "\n") }
func cert() string { return encoded(certificate + "\n" + body + "\n") }

func wrapped(value string, width int) string {
	var lines []string
	for ; len(value) > width; value = value[width:] {
		lines = append(lines, value[:width])
	}
	return "  " + strings.Join(append(lines, value), "\r\n  ") + "\n"
}

// lines feeds text to a new scanner, at most size bytes at a time, and returns the lines it reported.
func lines(t *testing.T, e *EncodedKeys, found *[]int, text string, size int) []int {
	t.Helper()
	for len(text) > 0 {
		n := min(size, len(text))
		written, err := io.WriteString(e, text[:n])
		if err != nil || written != n {
			t.Fatalf("wrote %d of %d: %v", written, n, err)
		}
		// Checked by hand: a value of a megabyte is written a byte at a time.
		if len(e.text) != step || cap(e.decoded) > 2*step || len(e.breaks) > e.held+1 {
			t.Fatalf("memory grew: text %d, decoded %d, breaks %d for %d held", len(e.text), cap(e.decoded), len(e.breaks), e.held)
		}
		text = text[n:]
	}
	e.Close()
	return *found
}

func scanner() (*EncodedKeys, *[]int) {
	found := &[]int{}
	return NewEncodedKeys(func(line int) { *found = append(*found, line) }), found
}

func TestEncodedKeys(t *testing.T) {
	t.Parallel()
	both := encoded(certificate + "\n" + body + "\n" + header + "\n" + body + "\n")
	for _, tc := range []struct {
		name, text string
		want       []int
	}{
		{"a value on its line", "a: 1\nclient-key-data: " + key() + "\n", []int{2}},
		{"nothing after it", key(), []int{1}},
		{"wrapped", "one\ntwo\n" + wrapped(key(), 20), []int{3}},
		{"the marker itself wrapped", "one\n" + wrapped(key(), 5), []int{2}},
		{"after a certificate in one value", "k: " + both, []int{1}},
		{"after a certificate value with no break", strings.TrimRight(cert(), "=") + strings.TrimRight(key(), "="), []int{1}},
		{"two values on two lines", key() + "\n\n" + key(), []int{1, 3}},
		{"two values on one line report it once", key() + " " + key(), []int{1}},
		{"after blank lines that open the input", "\n\n\n" + key(), []int{4}},
		{"after a value that ended and blank lines", key() + `"` + "\n\n" + key(), []int{1, 3}},
		{"an unpadded header alone", strings.TrimRight(encoded(header), "="), []int{1}},
		{"a certificate", "tls.crt: " + cert(), nil},
		{"a wrapped certificate", wrapped(cert(), 20), nil},
		{"a public key", encoded("-----BEGIN " + "PUBLIC KEY-----"), nil},
		{"a header inside other text", encoded("see " + header), nil},
		{"the start alone", encodedBegin, nil},
		{"part of the start", encodedBegin[:13], nil},
		{"a value broken by a quote", key()[:20] + `" + "` + key()[20:], nil},
		{"a value cut one byte into a group", key() + "A", []int{1}},
		{"plain text", "nothing here\n\n\n", nil},
		{"empty", "", nil},
	} {
		for _, size := range []int{1, 7, 1 << 20} {
			t.Run(tc.name, func(t *testing.T) {
				e, found := scanner()
				got := lines(t, e, found, tc.text, size)
				if tc.want == nil {
					assert.Empty(t, got, size)
				} else {
					assert.Equal(t, tc.want, got, size)
				}
				assert.Equal(t, len(tc.want) > 0, EncodedPrivateKey([]byte(tc.text)), "the check of one text agrees")
			})
		}
	}
}

// late is one value that holds a certificate's header, about size bytes of filler and then a key's header,
// which is shift bytes past a group of three.
func late(size, shift int) string {
	first := certificate + "\n"
	first += strings.Repeat("A", size-len(first)-size%3+shift)
	return encoded(first + header + "\n" + body + "\n")
}

// found returns the lines reported for text, written size bytes at a time.
func found(t *testing.T, text string, size int) []int {
	t.Helper()
	e, got := scanner()
	return lines(t, e, got, text, size)
}

func TestEncodedKeys_LongValues(t *testing.T) {
	t.Parallel()
	for shift := range 3 {
		t.Run(fmt.Sprintf("a key a megabyte into a value, %d past a group", shift), func(t *testing.T) {
			t.Parallel()
			text := "a: 1\nk: " + late(1<<20, shift)
			sizes := []int{7, step - 1, step, 1 << 30}
			if shift == 1 {
				sizes = append(sizes, 1)
			}
			for _, size := range sizes {
				assert.Equal(t, []int{2}, found(t, text, size), size)
			}
			// A header that is on a group boundary looks like a value's start, and is reported on its own line.
			if shift > 0 {
				assert.Equal(t, []int{2}, found(t, "a: 1\n"+wrapped(late(1<<20, shift), 64), 4096), "wrapped")
			}
			assert.True(t, EncodedPrivateKey([]byte(text)))
		})
	}
	t.Run("a value of a megabyte with no key", func(t *testing.T) {
		assert.Empty(t, found(t, encoded(certificate)+strings.Repeat("A", 1<<20), 4096))
	})
	t.Run("a long bundle of certificates in one value", func(t *testing.T) {
		assert.Empty(t, found(t, encoded(strings.Repeat(certificate+"\n"+body+"\n", 20_000)), 4096))
	})
	t.Run("many certificates and then a key", func(t *testing.T) {
		assert.Empty(t, found(t, strings.Repeat(cert()+"\n", 20_000), 4096))
		assert.Equal(t, []int{20_001}, found(t, strings.Repeat(cert()+"\n", 20_000)+key(), 4096))
	})
}

// The text is judged a step at a time, so what is looked for is put across the end of a step, at every
// position, as well as across two writes.
func TestEncodedKeys_Splits(t *testing.T) {
	t.Parallel()
	// The longest header there is, with the key header off a group of three.
	longest := "-----BEGIN " + strings.Repeat("a", 64) + "PRIVATE " + "KEY-----"
	require.Len(t, longest, headerSpan)
	t.Run("the header's text across the end of a step", func(t *testing.T) {
		t.Parallel()
		value := encoded(certificate + "\n" + longest + "\n" + body)
		for before := range len(value) + len(encodedBegin) {
			require.Equal(t, []int{1}, found(t, strings.Repeat(".", step-before)+value, 1<<30), before)
		}
	})
	t.Run("the decoded header across two searches", func(t *testing.T) {
		t.Parallel()
		// A step of text is about three quarters as much once decoded.
		for size := step*3/4 - 2*headerSpan; size < step*3/4+headerSpan; size++ {
			first := certificate + "\n"
			first += strings.Repeat("A", size-len(first))
			require.Equal(t, []int{1}, found(t, encoded(first+longest+"\n"+body), 1<<30), size)
		}
	})
	t.Run("the header's text across two writes", func(t *testing.T) {
		t.Parallel()
		value := encoded(certificate + "\n" + longest + "\n" + body)
		for at := range len(value) {
			e, got := scanner()
			for _, part := range []string{value[:at], value[at:]} {
				_, err := io.WriteString(e, part)
				require.NoError(t, err)
			}
			e.Close()
			require.Equal(t, []int{1}, *got, at)
		}
	})
	t.Run("the next value's start across the end of a step and two writes", func(t *testing.T) {
		t.Parallel()
		first := strings.TrimRight(cert(), "=")
		// Each count of extra bytes leaves the next value at another place in the first one's groups, so it is
		// read only if it is found as a start.
		for extra := range 4 {
			long := first + strings.Repeat("A", step+extra-len(first))
			for before := range len(encodedBegin) + 8 {
				text := long[:step-before] + key()
				require.Equal(t, []int{1}, found(t, text, 1<<30), "%d %d", extra, before)
				e, got := scanner()
				for _, part := range []string{text[:step], text[step:]} {
					_, err := io.WriteString(e, part)
					require.NoError(t, err)
				}
				e.Close()
				require.Equal(t, []int{1}, *got, "%d %d", extra, before)
			}
			short := first + strings.Repeat("A", extra) + key()
			for at := range len(short) {
				e, got := scanner()
				for _, part := range []string{short[:at], short[at:]} {
					_, err := io.WriteString(e, part)
					require.NoError(t, err)
				}
				e.Close()
				require.Equal(t, []int{1}, *got, "%d %d", extra, at)
			}
		}
	})
	t.Run("line numbers hold over many steps", func(t *testing.T) {
		t.Parallel()
		text := strings.Repeat("x\n", 3*step) + wrapped(late(4*step, 1), 20) + "\"\n" + key()
		end := 3*step + strings.Count(wrapped(late(4*step, 1), 20), "\n") + 2
		assert.Equal(t, []int{3*step + 1, end}, found(t, text, 1000))
	})
	t.Run("line breaks inside a value are counted, not kept", func(t *testing.T) {
		t.Parallel()
		e, got := scanner()
		_, err := io.WriteString(e, key()[:40])
		require.NoError(t, err)
		for range 100 {
			_, err = io.WriteString(e, strings.Repeat("\n \n", 1000))
			require.NoError(t, err)
		}
		assert.LessOrEqual(t, len(e.breaks), e.held+1)
		_, err = io.WriteString(e, "\"\n"+key())
		require.NoError(t, err)
		e.Close()
		assert.Equal(t, []int{1, 200_002}, *got)
	})
}

// From is never past the line that a later report names.
func TestEncodedKeys_From(t *testing.T) {
	t.Parallel()
	e, got := scanner()
	write := func(text string) {
		_, err := io.WriteString(e, text)
		require.NoError(t, err)
	}
	assert.Equal(t, 1, e.From())
	write(strings.Repeat(".\n", step))
	assert.Greater(t, e.From(), 1, "what has been judged is past")
	assert.LessOrEqual(t, e.From(), step+1)
	write(late(2*step, 1)[:2*step])
	write(strings.Repeat("\n", 100) + strings.Repeat("A", step))
	assert.Equal(t, step+1, e.From(), "the value that has not ended")
	assert.Empty(t, *got)
	write("\"" + strings.Repeat(".", step))
	assert.Greater(t, e.From(), step+1)
}

// headerSpan is the longest match of the pattern, so it grows when the pattern does.
func TestHeaderSpan(t *testing.T) {
	t.Parallel()
	var longest func(*syntax.Regexp) int
	longest = func(re *syntax.Regexp) int {
		var sum, most int
		for _, sub := range re.Sub {
			n := longest(sub)
			sum, most = sum+n, max(most, n)
		}
		switch re.Op {
		case syntax.OpLiteral:
			return len(string(re.Rune))
		case syntax.OpCharClass:
			require.Less(t, re.Rune[len(re.Rune)-1], rune(utf8.RuneSelf), "a class of one-byte characters")
			return 1
		case syntax.OpConcat:
			return sum
		case syntax.OpAlternate, syntax.OpCapture, syntax.OpQuest:
			return most
		case syntax.OpRepeat:
			require.GreaterOrEqual(t, re.Max, 0, "a repeat with a bound")
			return re.Max * most
		case syntax.OpEmptyMatch:
			return 0
		}
		require.Fail(t, "a part whose length is not known", "%v", re.Op)
		return 0
	}
	parsed, err := syntax.Parse(PrivateKeyHeader, syntax.Perl)
	require.NoError(t, err)
	assert.Equal(t, headerSpan, longest(parsed))
}

// The check of one text removes every kind of space, as the scanner of a stream does not.
func TestEncodedPrivateKey_OtherSpaces(t *testing.T) {
	t.Parallel()
	text := []byte(key()[:20] + "\u00a0\u2028" + key()[20:])
	assert.True(t, EncodedPrivateKey(text))
	assert.Empty(t, found(t, string(text), 1<<20))
}

func TestEmbeddedPrivateKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, text string
		want       bool
	}{
		{"in a JSON string", `{"private_key": "` + header + `\n` + body + `\n"}`, true},
		{"a PGP secret block", "-----BEGIN PGP " + "SECRET KEY BLOCK-----\n\n" + body, true},
		{"a header alone", header, false},
		{"a certificate", certificate + "\n" + body, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, EmbeddedPrivateKey([]byte(tc.text)))
		})
	}
}
