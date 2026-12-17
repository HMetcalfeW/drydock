package hack_test

import (
	"bytes"
	"encoding/hex"
	"encoding/pem"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// der is a DER element: tag, a definite length of the fewest bytes, content.
func der(tag byte, content ...[]byte) []byte {
	body := bytes.Join(content, nil)
	return append(append([]byte{tag}, derLength(len(body))...), body...)
}

// derLength is a DER length of up to 0xffff in the fewest bytes, or the length itself for a test to splice.
func derLength(n int) []byte {
	if n < 0 || n > 0xffff {
		panic("a test DER element longer than 0xffff")
	}
	switch {
	case n < 0x80:
		return []byte{byte(n)}
	case n < 0x100:
		return []byte{0x81, byte(n)}
	default:
		return []byte{0x82, byte(n >> 8), byte(n & 0xff)}
	}
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

// certWith is a certificate shaped as der_extensions walks it: tbsCertificate with a version, a serial and
// the [3] block holding exts, then a signature algorithm and value that are never read.
func certWith(exts ...[]byte) []byte {
	tbs := [][]byte{der(0xa0, der(0x02, []byte{2})), der(0x02, []byte{1})}
	if exts != nil {
		tbs = append(tbs, der(0xa3, der(0x30, exts...)))
	}
	return der(0x30, der(0x30, tbs...), der(0x30, der(0x06, []byte{0x2a, 0x86, 0x48, 0xce, 0x3d, 0x04, 0x03, 0x02})), der(0x03, []byte{0, 1}))
}

// TestDERExtensions: der_extensions prints each extension of a well-formed certificate and "bad" for DER it
// cannot walk, so that check_local_chain refuses it.
func TestDERExtensions(t *testing.T) {
	t.Parallel()
	oidBasic := der(0x06, mustHex(t, "551d13"))
	oidSKI := der(0x06, mustHex(t, "551d0e"))
	critical := der(0x01, []byte{0xff})
	basicValue := der(0x04, mustHex(t, "30060101ff020100"))
	skiValue := der(0x04, mustHex(t, "04020102"))
	good := certWith(der(0x30, oidBasic, critical, basicValue), der(0x30, oidSKI, skiValue))
	twoBlocks := der(0x30, der(0x30, der(0xa0, der(0x02, []byte{2})),
		der(0xa3, der(0x30, der(0x30, oidSKI, skiValue))), der(0xa3, der(0x30, der(0x30, oidSKI, skiValue)))))
	// The splices below take the certificate's header for two bytes: a short-form length.
	require.Less(t, len(good)-2, 0x80)
	for _, tc := range []struct {
		name string
		der  []byte
		want string
	}{
		{"a critical and a non-critical extension", good, "551d13 1 30060101ff020100\n551d0e 0 04020102\n"},
		{"no extensions", certWith(), ""},
		{"an explicit critical FALSE", certWith(der(0x30, oidBasic, der(0x01, []byte{0}), basicValue)), "bad\n"},
		{"a critical flag of two bytes", certWith(der(0x30, oidBasic, der(0x01, []byte{0xff, 0xff}), basicValue)), "bad\n"},
		{"an indefinite length", append(append([]byte{0x30, 0x80}, good[2:]...), 0, 0), "bad\n"},
		{"a length beyond the data", good[:len(good)-1], "bad\n"},
		{"an extension longer than its block",
			certWith(append(append([]byte{0x30}, derLength(len(oidBasic)+len(basicValue)+4)...), append(oidBasic, basicValue...)...)), "bad\n"},
		{"a length of four bytes", append(append([]byte{0x30, 0x84, 0, 0, 0}, derLength(len(good)-2)...), good[2:]...), "bad\n"},
		{"a byte after the certificate", append(append([]byte{}, good...), 0), "bad\n"},
		{"two extension blocks", twoBlocks, "bad\n"},
		{"an element after the value", certWith(der(0x30, oidSKI, skiValue, der(0x05))), "bad\n"},
		{"an extension without an OID", certWith(der(0x30, der(0x02, []byte{1}), skiValue)), "bad\n"},
		{"a value that is not an OCTET STRING", certWith(der(0x30, oidSKI, der(0x03, []byte{0, 1}))), "bad\n"},
		{"no input", nil, "bad\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "gateway-client.sh")
			path := filepath.Join(f.rec, "cert.der")
			writeFile(t, path, string(tc.der), 0o600)
			res := f.bash(t, `. "$1/hack/gateway-client.sh"; der_extensions < "$2"`, path)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, tc.want, res.stdout)
		})
	}
}

// TestCertExtensions: cert_extensions reads only a certificate. Any other PEM block, or none, is "bad";
// a certificate local-gateway.sh issues is walked.
func TestCertExtensions(t *testing.T) {
	t.Parallel()
	_, caPEM := goodLocalChain(t)
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte{0x30, 0x00}}))
	for _, tc := range []struct {
		name, pem, want string
	}{
		{"the constrained CA", caPEM, "551d13 1 30060101ff020100\n551d0f 1 03020106\n551d1e 1 301ba019300b82096c6f63616c686f7374300a87087f000001ffffffff\n"},
		{"a public key block", key, "bad\n"},
		{"a certificate block that is not base64 of a certificate", "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n", "bad\n"},
		{"no block", "text\n", "bad\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "gateway-client.sh")
			path := filepath.Join(f.rec, "cert.pem")
			writeFile(t, path, tc.pem, 0o600)
			// openssl's failure is the pipeline's status under pipefail; check_local_chain reads only the output.
			res := f.bash(t, `. "$1/hack/gateway-client.sh"; cert_extensions "$2"`, path)
			if tc.name != "the constrained CA" {
				assert.Equal(t, tc.want, res.stdout, res.stderr)
				return
			}
			require.Equal(t, 0, res.code, res.stderr)
			// Go orders extensions its own way, and the subject key identifier is the key's own.
			var fixed []string
			for _, line := range strings.Split(strings.TrimSuffix(res.stdout, "\n"), "\n") {
				if strings.HasPrefix(line, "551d0e ") {
					assert.Regexp(t, `^551d0e 0 0414[0-9a-f]{40}$`, line)
					continue
				}
				fixed = append(fixed, line)
			}
			assert.ElementsMatch(t, strings.Split(strings.TrimSuffix(tc.want, "\n"), "\n"), fixed)
		})
	}
}
