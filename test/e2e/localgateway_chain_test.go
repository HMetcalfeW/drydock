//go:build e2e

package e2e

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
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
}

// newTestCA is the CA local-gateway.sh issues, unless constrained is false or extra names another host.
func newTestCA(t *testing.T, constrained bool, pathLenZero bool, extra ...string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "drydock local orchestration CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		BasicConstraintsValid: true, IsCA: true, MaxPathLen: -1, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	if pathLenZero {
		tmpl.MaxPathLen, tmpl.MaxPathLenZero = 0, true
	}
	if constrained {
		tmpl.PermittedDNSDomainsCritical = true
		tmpl.PermittedDNSDomains = append([]string{"localhost"}, extra...)
		tmpl.PermittedIPRanges = []*net.IPNet{{IP: net.IPv4(127, 0, 0, 1).To4(), Mask: net.CIDRMask(32, 32)}}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return testCA{cert: cert, key: key}
}

func (ca testCA) pem() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw})
}

// server is a server certificate for localhost and 127.0.0.1, or for names when given, that ca signed.
func (ca testCA) server(t *testing.T, names ...string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:    []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	if len(names) > 0 {
		tmpl.DNSNames, tmpl.IPAddresses = names, nil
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
// local-gateway.sh issues, as hack/gateway-client.sh's check_local_chain does.
func TestCheckLocalChain(t *testing.T) {
	good := newTestCA(t, true, true)
	other := newTestCA(t, true, true)
	unconstrained := newTestCA(t, false, true)
	wide := newTestCA(t, true, true, "anthropic.com")
	deep := newTestCA(t, true, false)
	tests := []struct {
		name  string
		chain []byte
		want  string // the refusal; empty for the accepted chain
	}{
		{"the issued chain", joinPEM(good.server(t), good.pem()), ""},
		{"an unconstrained CA", joinPEM(unconstrained.server(t), unconstrained.pem()), "not limited to localhost and 127.0.0.1"},
		{"a CA that also permits anthropic.com", joinPEM(wide.server(t), wide.pem()), "not limited to localhost and 127.0.0.1"},
		{"a CA without pathlen 0", joinPEM(deep.server(t), deep.pem()), "not a CA limited to pathlen 0"},
		{"a last certificate that is not a CA", joinPEM(good.server(t), good.server(t)), "not a CA limited to pathlen 0"},
		{"a server certificate another CA signed", joinPEM(other.server(t), good.pem()), "did not sign its server certificate"},
		{"a server certificate for another host", joinPEM(good.server(t, "anthropic.com"), good.pem()), "not one for localhost and 127.0.0.1 only"},
		{"three certificates", joinPEM(good.server(t), good.pem(), good.pem()), "it holds 3 certificates"},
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
