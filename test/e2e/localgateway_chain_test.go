//go:build e2e

package e2e

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	raw  []byte // the certificate as the chain carries it
}

// caOptions vary the CA local-gateway.sh issues; the zero value is that CA.
type caOptions struct {
	unconstrained bool             // no name constraint
	extraName     string           // the name constraint also permits this DNS name
	noPathLen     bool             // the CA may sign other CAs
	extra         []pkix.Extension // extensions of its own
	twiceNamed    bool             // the name constraint appears twice
}

var (
	// mimicComment is a Netscape comment whose text, as openssl -text prints it, reads like the name constraint.
	mimicComment = pkix.Extension{Id: asn1.ObjectIdentifier{2, 16, 840, 1, 113730, 1, 13},
		Value: mustMarshal(asn1.MarshalWithParams("\nX509v3 Name Constraints: critical\n    Permitted:\n      DNS:localhost\n      IP:127.0.0.1/255.255.255.255\n", "ia5"))}
	// unknownExtension is an extension of an OID drydock does not issue, with a printable value.
	unknownExtension = pkix.Extension{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 32473, 1},
		Value: mustMarshal(asn1.MarshalWithParams("X509v3 Basic Constraints: critical CA:TRUE, pathlen:0", "utf8"))}
)

func mustMarshal(der []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return der
}

func newTestCA(t *testing.T, o caOptions) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "drydock local orchestration CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		BasicConstraintsValid: true, IsCA: true, MaxPathLen: 0, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, ExtraExtensions: o.extra,
	}
	if o.noPathLen {
		tmpl.MaxPathLen, tmpl.MaxPathLenZero = -1, false
	}
	if !o.unconstrained {
		tmpl.PermittedDNSDomainsCritical = true
		tmpl.PermittedDNSDomains = []string{"localhost"}
		if o.extraName != "" {
			tmpl.PermittedDNSDomains = append(tmpl.PermittedDNSDomains, o.extraName)
		}
		tmpl.PermittedIPRanges = []*net.IPNet{{IP: net.IPv4(127, 0, 0, 1).To4(), Mask: net.CIDRMask(32, 32)}}
	}
	// Go writes no extension twice: the second name constraint goes in under 2.5.29.99 and is renamed after.
	placeholder := []byte{0x06, 0x03, 0x55, 0x1d, 0x63}
	if o.twiceNamed {
		value, err := hex.DecodeString(localCAExtensions["2.5.29.30"][2:])
		require.NoError(t, err)
		tmpl.ExtraExtensions = append(tmpl.ExtraExtensions, pkix.Extension{Id: asn1.ObjectIdentifier{2, 5, 29, 99}, Critical: true, Value: value})
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	raw := der
	if o.twiceNamed {
		require.Equal(t, 1, bytes.Count(der, placeholder))
		raw = bytes.Replace(der, placeholder, []byte{0x06, 0x03, 0x55, 0x1d, 0x1e}, 1)
	}
	return testCA{cert: cert, key: key, raw: raw}
}

func (ca testCA) pem() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.raw})
}

// server is the server certificate local-gateway.sh issues, signed by ca: for localhost and 127.0.0.1, or
// for name when given, with extra extensions of its own.
func (ca testCA) server(t *testing.T, name string, extra ...pkix.Extension) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:    []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, ExtraExtensions: extra,
	}
	if name != "" {
		tmpl.Subject.CommonName, tmpl.DNSNames, tmpl.IPAddresses = name, []string{name}, nil
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func joinPEM(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// TestCheckLocalChain: the suite trusts the local gateway's CA only when it is the constrained one
// local-gateway.sh issues, with exactly its extensions, as hack/gateway-client.sh's check_local_chain does.
func TestCheckLocalChain(t *testing.T) {
	good := newTestCA(t, caOptions{})
	other := newTestCA(t, caOptions{})
	chainOf := func(ca testCA) []byte { return joinPEM(ca.server(t, ""), ca.pem()) }
	tests := []struct {
		name  string
		chain []byte
		want  string // the refusal; empty for the accepted chain
	}{
		{"the issued chain", chainOf(good), ""},
		{"an unconstrained CA", chainOf(newTestCA(t, caOptions{unconstrained: true})), "not limited to localhost and 127.0.0.1"},
		{"an unconstrained CA whose comment reads like a name constraint",
			chainOf(newTestCA(t, caOptions{unconstrained: true, extra: []pkix.Extension{mimicComment}})), "not limited to localhost and 127.0.0.1"},
		{"a constrained CA that also carries a comment", chainOf(newTestCA(t, caOptions{extra: []pkix.Extension{mimicComment}})),
			"carries an extension other than"},
		{"a CA with an extension of an unknown OID", chainOf(newTestCA(t, caOptions{extra: []pkix.Extension{unknownExtension}})),
			"carries an extension other than"},
		{"a CA with its name constraint twice", chainOf(newTestCA(t, caOptions{twiceNamed: true})), "duplicate"},
		{"a CA that also permits anthropic.com", chainOf(newTestCA(t, caOptions{extraName: "anthropic.com"})), "not limited to localhost and 127.0.0.1"},
		{"a CA without pathlen 0", chainOf(newTestCA(t, caOptions{noPathLen: true})), "not a CA limited to pathlen 0"},
		{"a last certificate that is not a CA", joinPEM(good.server(t, ""), good.server(t, "")), "not a CA limited to pathlen 0"},
		{"a server certificate another CA signed", joinPEM(other.server(t, ""), good.pem()), "did not sign its server certificate"},
		{"a server certificate for another host", joinPEM(good.server(t, "anthropic.com"), good.pem()), "not one for localhost and 127.0.0.1 only"},
		{"a server certificate with an extension of an unknown OID", joinPEM(good.server(t, "", unknownExtension), good.pem()),
			"not one for localhost and 127.0.0.1 only"},
		{"a server certificate with a comment", joinPEM(good.server(t, "", mimicComment), good.pem()), "not one for localhost and 127.0.0.1 only"},
		{"three certificates", joinPEM(good.server(t, ""), good.pem(), good.pem()), "it holds 3 certificates"},
		{"no certificate", nil, "it holds 0 certificates"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ca, err := checkLocalChain(tc.chain)
			if tc.want == "" {
				require.NoError(t, err)
				assert.Equal(t, good.pem(), ca)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Nil(t, ca)
		})
	}
}
