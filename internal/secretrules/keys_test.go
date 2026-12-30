package secretrules

import (
	"encoding/base64"
	"io"
	"strings"
	"testing"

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
		require.NoError(t, err)
		require.Equal(t, n, written)
		require.LessOrEqual(t, len(e.text), e.maxBytes+len(encodedBegin)+n, "no more than one value is held")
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
		{"an unpadded header alone", strings.TrimRight(encoded(header), "="), []int{1}},
		{"a certificate", "tls.crt: " + cert(), nil},
		{"a wrapped certificate", wrapped(cert(), 20), nil},
		{"a public key", encoded("-----BEGIN " + "PUBLIC KEY-----"), nil},
		{"a header inside other text", encoded("see " + header), nil},
		{"the start alone", encodedBegin, nil},
		{"part of the start", encodedBegin[:13], nil},
		{"a value broken by a quote", key()[:20] + `" + "` + key()[20:], nil},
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
				assert.Equal(t, len(tc.want) > 0, EncodedPrivateKey([]byte(tc.text)), "the unbounded check agrees")
			})
		}
	}
}

func TestEncodedKeys_Bounds(t *testing.T) {
	t.Parallel()
	// A value whose key header starts after about size bytes of base64, a certificate's header first. The
	// header is one byte off a group of three, so it does not itself look like the start of a value.
	after := func(size int) string {
		first := certificate + "\n"
		first += strings.Repeat("A", size/4*3+1-len(first))
		return encoded(first + header + "\n" + body + "\n")
	}
	for _, tc := range []struct {
		name, text string
		want       []int
	}{
		{"a key within the bound", after(MaxEncodedBytes - 1024), []int{1}},
		{"a key past the bound is not seen", after(MaxEncodedBytes + 1024), nil},
		{"a value far longer than the bound", encoded(certificate) + strings.Repeat("A", 4*MaxEncodedBytes), nil},
		{"a key after a value that the bound cut", encoded(certificate) + strings.Repeat("A", 2*MaxEncodedBytes) + key(), []int{1}},
	} {
		for _, size := range []int{4096, 1 << 30} {
			t.Run(tc.name, func(t *testing.T) {
				e, found := scanner()
				if size > len(tc.text) {
					// One write holds what it was given, so only the answer is checked.
					_, err := io.WriteString(e, tc.text)
					require.NoError(t, err)
					e.Close()
					assert.Len(t, *found, len(tc.want))
					return
				}
				assert.Len(t, lines(t, e, found, tc.text, size), len(tc.want))
			})
		}
	}
	t.Run("a value that the bound cuts inside the next one's start", func(t *testing.T) {
		for short := range len(encodedBegin) + 1 {
			start := encoded(certificate)
			start = strings.TrimRight(start, "=")
			text := start + strings.Repeat("A", MaxEncodedBytes+len(encodedBegin)-len(start)-short) + key()
			e, found := scanner()
			assert.Equal(t, []int{1}, lines(t, e, found, text, 4096), short)
		}
	})
	t.Run("a header on a group boundary past the bound starts a value of its own", func(t *testing.T) {
		first := certificate + "\n"
		first += strings.Repeat("A", MaxEncodedBytes-len(first)+(3-MaxEncodedBytes%3))
		e, found := scanner()
		assert.Equal(t, []int{1}, lines(t, e, found, encoded(first+header+"\n"), 4096))
	})
	t.Run("line breaks after a value that has not ended are counted, not kept", func(t *testing.T) {
		e, found := scanner()
		_, err := io.WriteString(e, key()[:40])
		require.NoError(t, err)
		for range 100 {
			_, err = io.WriteString(e, strings.Repeat("\n \n", 1000))
			require.NoError(t, err)
		}
		assert.LessOrEqual(t, len(e.breaks), len(e.text)+1)
		_, err = io.WriteString(e, "\"\n"+key())
		require.NoError(t, err)
		e.Close()
		assert.Equal(t, []int{1, 200_002}, *found)
	})
	t.Run("the unbounded check reads past the bound", func(t *testing.T) {
		assert.True(t, EncodedPrivateKey([]byte(after(MaxEncodedBytes+1024))))
	})
	t.Run("as many certificates as are decoded", func(t *testing.T) {
		e, found := scanner()
		assert.Empty(t, lines(t, e, found, strings.Repeat(cert()+"\n", MaxEncodedValues), 4096))
	})
	t.Run("one more is reported and nothing after it is read", func(t *testing.T) {
		e, found := scanner()
		text := strings.Repeat(cert()+"\n", MaxEncodedValues+1) + strings.Repeat(key()+"\n", 3)
		assert.Equal(t, []int{MaxEncodedValues + 1}, lines(t, e, found, text, 4096))
		assert.True(t, e.full)
		_, err := io.WriteString(e, key())
		require.NoError(t, err)
		e.Close()
		assert.Len(t, *found, 1)
	})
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
