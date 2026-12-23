package hack_test

import (
	"bytes"
	"crypto"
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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixtureFilterID is the image ID the docker stub reports for drydock/orchestration-filter:dev.
const fixtureFilterID = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fixtureFilterTag is the tag local-gateway.sh derives from it.
const fixtureFilterTag = "drydock/orchestration-filter:dev-0123456789ab"

// The snapshot store's image ID and tag, different from the filter's: each tag comes from its own image.
const (
	fixtureStoreID  = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	fixtureStoreTag = "drydock/snapshot-store:dev-fedcba987654"
)

// localGatewayKubectlStub serves local-gateway.sh: the TLS Secret is the file LG_SECRET (absent when
// unset), `create secret tls` copies the chain to tls.crt and the key's path to tls.key.path in the recorder
// directory (and the test key itself to tls.key), and the Gateway, HTTPRoute and Service are ready and private.
// ConfigMap kube-system/coredns is the file LG_COREDNS (kind's own unless set), and what replaces it goes to
// coredns.replaced, or meets a conflict with LG_COREDNS_CONFLICT.
const localGatewayKubectlStub = `case " $* " in
  *" get secret drydock-orchestration-tls "*)
    [ -n "${LG_SECRET:-}" ] || { echo 'Error from server (NotFound): secrets "drydock-orchestration-tls" not found' >&2; exit 1; }
    cat "$LG_SECRET" ;;
  *" delete secret drydock-orchestration-tls --ignore-not-found "*) ;;
  *" create secret tls drydock-orchestration-tls "*)
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --cert) cp "$2" "$REC/tls.crt" ;;
        --key) printf '%s\n' "$2" > "$REC/tls.key.path"; [ -s "$2" ] || exit 70; cp "$2" "$REC/tls.key" ;;
      esac
      shift
    done ;;
  *" rollout status deployment/orchestration-filter "*) ;;
  *" rollout status deployment/drydock-snapshots "*) [ -z "${LG_STORE_STUCK:-}" ] || exit 1 ;;
  *" -n kube-system get configmap coredns -o json "*) cat "${LG_COREDNS:-$REC/coredns.json}" ;;
  *" -n kube-system replace -f - "*)
    [ -z "${LG_COREDNS_CONFLICT:-}" ] || { echo 'Error from server (Conflict): the object has been modified' >&2; exit 1; }
    cat >"$REC/coredns.replaced" ;;
  *" get gateway orchestration -o json "*)
    echo '{"metadata":{"generation":1},"status":{"conditions":[{"type":"Accepted","status":"True","observedGeneration":1},{"type":"Programmed","status":"True","observedGeneration":1}],"listeners":[{"name":"https","attachedRoutes":1,"conditions":[{"type":"ResolvedRefs","status":"True","observedGeneration":1}]}]}}' ;;
  *" get httproute orchestration -o json "*)
    echo '{"metadata":{"generation":1},"status":{"parents":[{"parentRef":{"name":"orchestration","sectionName":"https"},"conditions":[{"type":"Accepted","status":"True","observedGeneration":1},{"type":"ResolvedRefs","status":"True","observedGeneration":1}]}]}}' ;;
  *" get svc orchestration -o json "*)
    echo "{\"spec\":{\"type\":\"${LG_SVC_TYPE:-ClusterIP}\",\"ports\":[{\"port\":443}]}}" ;;
  *) exit 64 ;;
esac`

// localGatewayFixture runs local-gateway.sh: verified kubectl, helm, kind and jq stubs, a docker stub, and
// the system's own openssl, so the certificate is a real one.
func localGatewayFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "local-gateway.sh", "gateway-client.sh")
	f.gitInit(t)
	writeFile(t, filepath.Join(f.rec, "coredns.json"), corednsConfigMap(t, kindCorefile), 0o600)
	f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
	f.trusted(t, "kubectl", localGatewayKubectlStub)
	f.trusted(t, "helm", `case " $* " in
  *" status drydock "*) [ -z "${LG_NO_RELEASE:-}" ] || { echo 'Error: release: not found' >&2; exit 1; } ;;
  *" get values drydock "*)
    [ -z "${LG_VALUES_FAIL:-}" ] || { echo 'Error: Kubernetes cluster unreachable: LG-VALUES-CANARY' >&2; exit 1; }
    printf '%s\n' "${LG_RELEASE_VALUES-null}" ;;
  *" upgrade drydock "*)
    prev=""
    for arg; do
      [ "$prev" != -f ] || cp "$arg" "$REC/overlay.yaml"
      prev="$arg"
    done ;;
  *) exit 64 ;;
esac`)
	f.trusted(t, "kind", `case "$1" in
  get) cat <<'KUBECONFIG_EOF'
`+kubeconfigBody+`KUBECONFIG_EOF
    ;;
  load) ;;
  *) exit 64 ;;
esac`)
	// The system's openssl, which fails the server certificate's signing with LG_OPENSSL_FAIL.
	f.stub(t, "openssl", `case " $* " in
  *" -CAkey "*) [ -z "${LG_OPENSSL_FAIL:-}" ] || { echo 'openssl: planted failure' >&2; exit 1; } ;;
esac
exec '`+filepath.Join(f.sys, "openssl")+`' "$@"`)
	f.stub(t, "docker", `case "$1" in
  build) [ -z "${LG_BUILD_FAIL:-}" ] || exit 1 ;;
  image) case "$*" in *drydock/snapshot-store:*) echo '`+fixtureStoreID+`' ;; *) echo '`+fixtureFilterID+`' ;; esac ;;
  tag) ;;
  *) exit 64 ;;
esac`)
	_, err := os.Stat(filepath.Join(f.sys, "openssl"))
	require.NoError(t, err, "the tests issue a real certificate with the system's openssl")
	return f
}

const wantLocalOverlay = `orchestration:
  enabled: true
  hostname: localhost
  tlsSecretRef: drydock-orchestration-tls
  publicPort: 18443
  filterImage: ` + fixtureFilterTag + `
  snapshotImage: ` + fixtureStoreTag + `
  allowedSubjects:
    - system:serviceaccount:kagent:drydock-orchestrator
  allowedAgents:
    - sample
    - review
    - triage
    - security-review
    - security-verify
    - security-audit
    - security-audit-max
    - general-fast
    - general-deep
    - test-gaps
    - docs-check
    - finding-check
    - threat-model
    - e2e-claude-sonnet-5-5
    - e2e-claude-haiku-5-5
`

func parseCertificates(t *testing.T, data []byte) []*x509.Certificate {
	t.Helper()
	var certs []*x509.Certificate
	for rest := data; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		require.Equal(t, "CERTIFICATE", block.Type)
		cert, err := x509.ParseCertificate(block.Bytes)
		require.NoError(t, err)
		certs = append(certs, cert)
	}
	return certs
}

// localChain is a variant of the chain local-gateway.sh issues: a server certificate for localhost and
// 127.0.0.1, then its CA, limited to pathlen 0 and by a critical name constraint to localhost and
// 127.0.0.1. Each field breaks one property a client checks.
type localChain struct {
	validFor      time.Duration // of the server certificate; 0 is 397 days
	unconstrained bool          // the CA has no name constraint
	extraName     string        // the CA also permits this DNS name
	noPathLen     bool          // the CA may sign other CAs
	serverForName string        // the server certificate names this host instead of localhost and 127.0.0.1
	nonCALast     bool          // the last certificate is the server certificate again
	foreignSigner bool          // another CA, with the same constraints, signed the server certificate
	threeCerts    bool          // the CA appears twice
	caExtra       []pkix.Extension
	serverExtra   []pkix.Extension
	twiceNamed    bool // the CA carries its name constraint twice
	// pem writes the chain from the server certificate and the CA, both PEM, instead of concatenating them.
	pem func(t *testing.T, server, ca string) string
}

func lastLine(block string, edit func(string) string) string {
	lines := strings.Split(strings.TrimSuffix(block, "\n"), "\n")
	lines[len(lines)-1] = edit(lines[len(lines)-1])
	return strings.Join(lines, "\n") + "\n"
}

func firstLine(block string, edit func(string) string) string {
	first, rest, _ := strings.Cut(block, "\n")
	return edit(first) + "\n" + rest
}

func evilCA(t *testing.T) string {
	t.Helper()
	cert, _ := localChain{unconstrained: true, noPathLen: true}.newCA(t)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}

func withSpace(line string) string { return line + " " }

// The PEM variants openssl reads and a strict reader must refuse: each could hide a second CA in what a
// lax split takes for the CA's block.
var (
	smuggledAfterSpaces = func(t *testing.T, server, ca string) string {
		t.Helper()
		return server + lastLine(ca, withSpace) + firstLine(evilCA(t), withSpace)
	}
	carriageReturns = func(_ *testing.T, server, ca string) string {
		return server + strings.ReplaceAll(ca, "\n", "\r\n")
	}
	x509Label = func(_ *testing.T, server, ca string) string {
		return server + strings.ReplaceAll(ca, "BEGIN CERTIFICATE", "BEGIN X509 CERTIFICATE")
	}
	smuggledUnderX509Label = func(t *testing.T, server, ca string) string {
		t.Helper()
		return server + ca + strings.ReplaceAll(strings.ReplaceAll(evilCA(t), "BEGIN CERTIFICATE", "BEGIN X509 CERTIFICATE"),
			"END CERTIFICATE", "END X509 CERTIFICATE")
	}
	textInsideABlock = func(_ *testing.T, server, ca string) string {
		return server + firstLine(ca, func(line string) string { return line + "\nComment: not base64" })
	}
	textBetweenBlocks = func(_ *testing.T, server, ca string) string { return server + "stray text\n" + ca }
)

// mimicComment is a Netscape comment whose text, as openssl -text prints it, reads like the CA's name
// constraint; unknownExtension is an extension of an OID drydock does not issue, with a printable value.
var (
	mimicComment = pkix.Extension{Id: asn1.ObjectIdentifier{2, 16, 840, 1, 113730, 1, 13},
		Value: mustMarshal(asn1.MarshalWithParams("\nX509v3 Name Constraints: critical\n    Permitted:\n      DNS:localhost\n      IP:127.0.0.1/255.255.255.255\n", "ia5"))}
	unknownExtension = pkix.Extension{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 32473, 1},
		Value: mustMarshal(asn1.MarshalWithParams("X509v3 Basic Constraints: critical CA:TRUE, pathlen:0", "utf8"))}
)

func mustMarshal(der []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return der
}

// nameConstraintDER is the value of the name constraint local-gateway.sh issues.
const nameConstraintDER = "301ba019300b82096c6f63616c686f7374300a87087f000001ffffffff"

// issue returns the chain as PEM, the CA as PEM, and the CA and its key for issuing more.
func (c localChain) issue(t *testing.T) (chain, ca string, caCert *x509.Certificate, caKey *ecdsa.PrivateKey) {
	t.Helper()
	caCert, caKey = c.newCA(t)
	signer, signerKey := caCert, caKey
	if c.foreignSigner {
		signer, signerKey = c.newCA(t)
	}
	names, ips := []string{"localhost"}, []net.IP{net.IPv4(127, 0, 0, 1)}
	if c.serverForName != "" {
		names, ips = []string{c.serverForName}, nil
	}
	validFor := c.validFor
	if validFor == 0 {
		validFor = 397 * 24 * time.Hour
	}
	server := issueServer(t, signer, signerKey, names, ips, validFor, c.serverExtra...)
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw}))
	last := caPEM
	if c.nonCALast {
		last = server
	}
	chain = server + last
	if c.threeCerts {
		chain += caPEM
	}
	if c.pem != nil {
		chain = c.pem(t, server, caPEM)
	}
	return chain, caPEM, caCert, caKey
}

func (c localChain) newCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "drydock local orchestration CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(825 * 24 * time.Hour),
		BasicConstraintsValid: true, IsCA: true, MaxPathLen: 0, MaxPathLenZero: !c.noPathLen,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	if c.noPathLen {
		tmpl.MaxPathLen = -1
	}
	if !c.unconstrained {
		tmpl.PermittedDNSDomainsCritical = true
		tmpl.PermittedDNSDomains = []string{"localhost"}
		if c.extraName != "" {
			tmpl.PermittedDNSDomains = append(tmpl.PermittedDNSDomains, c.extraName)
		}
		tmpl.PermittedIPRanges = []*net.IPNet{{IP: net.IPv4(127, 0, 0, 1).To4(), Mask: net.CIDRMask(32, 32)}}
	}
	tmpl.ExtraExtensions = c.caExtra
	// Go writes no extension twice: the second name constraint goes in under 2.5.29.99, renamed afterwards
	// (the CA's signature no longer matches, which no check reaches first).
	placeholder := []byte{0x06, 0x03, 0x55, 0x1d, 0x63}
	if c.twiceNamed {
		value, err := hex.DecodeString(nameConstraintDER)
		require.NoError(t, err)
		tmpl.ExtraExtensions = append(tmpl.ExtraExtensions, pkix.Extension{Id: asn1.ObjectIdentifier{2, 5, 29, 99}, Critical: true, Value: value})
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	if c.twiceNamed {
		require.Equal(t, 1, bytes.Count(der, placeholder))
		cert.Raw = bytes.Replace(der, placeholder, []byte{0x06, 0x03, 0x55, 0x1d, 0x1e}, 1)
	}
	return cert, key
}

// issueServer returns a server certificate for names and ips that ca signed, as PEM.
func issueServer(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, names []string, ips []net.IP, validFor time.Duration,
	extra ...pkix.Extension,
) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: names[0]},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(validFor),
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, DNSNames: names, IPAddresses: ips,
		ExtraExtensions: extra,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

var (
	goodChainOnce           sync.Once
	goodChainPEM, goodCAPEM string
)

// requireOnlyTheConstrainedCA: a CA file a client wrote holds exactly one certificate, the constrained CA.
func requireOnlyTheConstrainedCA(t *testing.T, data []byte) {
	t.Helper()
	certs := parseCertificates(t, data)
	require.Len(t, certs, 1, "exactly one certificate")
	assert.True(t, certs[0].IsCA)
	assert.True(t, certs[0].PermittedDNSDomainsCritical)
	assert.Equal(t, []string{"localhost"}, certs[0].PermittedDNSDomains)
}

// goodLocalChain is one valid chain for the whole test process: the gateway kubectl stub serves it.
func goodLocalChain(t *testing.T) (chain, ca string) {
	t.Helper()
	goodChainOnce.Do(func() { goodChainPEM, goodCAPEM, _, _ = localChain{}.issue(t) })
	return goodChainPEM, goodCAPEM
}

// badLocalChains are the chains every reader of the local CA must refuse, with the reason it gives.
var badLocalChains = []struct {
	name  string
	chain localChain
	want  string
}{
	{"an unconstrained CA", localChain{unconstrained: true}, "not limited to localhost and 127.0.0.1"},
	{"a CA that also permits anthropic.com", localChain{extraName: "anthropic.com"}, "not limited to localhost and 127.0.0.1"},
	{"a CA without pathlen 0", localChain{noPathLen: true}, "not a CA limited to pathlen 0"},
	{"a last certificate that is not a CA", localChain{nonCALast: true}, "not a CA limited to pathlen 0"},
	{"a server certificate another CA signed", localChain{foreignSigner: true}, "did not sign its server certificate"},
	{"a server certificate for another host", localChain{serverForName: "anthropic.com"}, "not one for localhost and 127.0.0.1 only"},
	{"three certificates", localChain{threeCerts: true}, "it holds 3 certificates"},
	{"an unconstrained CA whose comment reads like a name constraint", localChain{unconstrained: true, caExtra: []pkix.Extension{mimicComment}},
		"not limited to localhost and 127.0.0.1"},
	{"a constrained CA that also carries a comment", localChain{caExtra: []pkix.Extension{mimicComment}}, "carries an extension other than"},
	{"a CA with an extension of an unknown OID", localChain{caExtra: []pkix.Extension{unknownExtension}}, "carries an extension other than"},
	{"a CA with its name constraint twice", localChain{twiceNamed: true}, "carries an extension other than"},
	{"a server certificate with an extension of an unknown OID", localChain{serverExtra: []pkix.Extension{unknownExtension}},
		"not one for localhost and 127.0.0.1 only"},
	{"a server certificate with a comment", localChain{serverExtra: []pkix.Extension{mimicComment}}, "not one for localhost and 127.0.0.1 only"},
	{"a second CA smuggled after trailing spaces", localChain{pem: smuggledAfterSpaces}, "is not plain PEM"},
	{"carriage returns", localChain{pem: carriageReturns}, "is not plain PEM"},
	{"the CA under the X509 CERTIFICATE label", localChain{pem: x509Label}, "is not plain PEM"},
	{"a second CA under the X509 CERTIFICATE label", localChain{pem: smuggledUnderX509Label}, "is not plain PEM"},
	{"text inside a block", localChain{pem: textInsideABlock}, "is not plain PEM"},
	{"text between the blocks", localChain{pem: textBetweenBlocks}, "is not plain PEM"},
}

// writeSecretCert writes a self-signed certificate for localhost that ends after validFor, as the
// Secret's tls.crt.
func writeSecretCert(t *testing.T, path string, validFor time.Duration) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"}, DNSNames: []string{"localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(validFor),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	writeFile(t, path, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), 0o600)
}

func TestLocalGatewayInstalls(t *testing.T) {
	t.Parallel()
	f := localGatewayFixture(t)
	tmp := shortTmp(t)
	require.NoError(t, os.MkdirAll(tmp, 0o700))
	res := f.run(t, "local-gateway.sh", nil, "TMPDIR="+tmp)
	require.Equal(t, 0, res.code, res.stderr)
	assert.Contains(t, res.stderr, "the orchestration gateway is ready")

	docker := f.callsTo(t, "docker")
	require.Len(t, docker, 6)
	assert.Equal(t, "docker\tbuild\t--provenance=false\t--sbom=false\t-q\t-t\tdrydock/orchestration-filter:dev\t-f\t"+
		filepath.Join(f.root, "images", "orchestration-filter", "Dockerfile")+"\t"+f.root, docker[0])
	assert.Equal(t, "docker\ttag\tdrydock/orchestration-filter:dev\t"+fixtureFilterTag, docker[2])
	assert.Contains(t, f.callsTo(t, "kind"), "kind\tload\tdocker-image\t"+fixtureFilterTag+"\t--name\tdrydock")
	assert.Equal(t, "docker\tbuild\t--provenance=false\t--sbom=false\t-q\t-t\tdrydock/snapshot-store:dev\t-f\t"+
		filepath.Join(f.root, "images", "snapshot-store", "Dockerfile")+"\t"+f.root, docker[3])
	assert.Equal(t, "docker\ttag\tdrydock/snapshot-store:dev\t"+fixtureStoreTag, docker[5])
	assert.Contains(t, f.callsTo(t, "kind"), "kind\tload\tdocker-image\t"+fixtureStoreTag+"\t--name\tdrydock")
	for _, tool := range []string{"docker", "kind"} {
		// The fixture's own .test-env names a KUBECONFIG; the script's generated one is in the scratch home.
		for _, env := range f.childEnvs(t, tool) {
			assert.NotContains(t, env["KUBECONFIG"], "drydock-home.", "%s needs no cluster credentials", tool)
		}
	}

	chain, err := os.ReadFile(filepath.Join(f.rec, "tls.crt"))
	require.NoError(t, err)
	certs := parseCertificates(t, chain)
	require.Len(t, certs, 2)
	server, ca := certs[0], certs[1]
	assert.False(t, server.IsCA)
	assert.Equal(t, []string{"localhost"}, server.DNSNames)
	require.Len(t, server.IPAddresses, 1)
	assert.True(t, server.IPAddresses[0].Equal(net.IPv4(127, 0, 0, 1)))
	assert.Equal(t, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, server.ExtKeyUsage)
	assert.True(t, ca.IsCA)
	assert.Equal(t, "drydock local orchestration CA", ca.Subject.CommonName)
	// The CA can vouch for nothing but this server: pathlen 0 and a critical constraint to localhost and 127.0.0.1.
	assert.True(t, ca.MaxPathLenZero)
	assert.Zero(t, ca.MaxPathLen)
	assert.Equal(t, x509.KeyUsageCertSign|x509.KeyUsageCRLSign, ca.KeyUsage)
	assert.True(t, ca.PermittedDNSDomainsCritical)
	assert.Equal(t, []string{"localhost"}, ca.PermittedDNSDomains)
	require.Len(t, ca.PermittedIPRanges, 1)
	assert.Equal(t, "127.0.0.1/32", ca.PermittedIPRanges[0].String())
	assert.Empty(t, ca.ExcludedDNSDomains)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	_, err = server.Verify(x509.VerifyOptions{DNSName: "localhost", Roots: roots})
	require.NoError(t, err, "the CA a client reads from the Secret verifies the server")
	keyPath, err := os.ReadFile(filepath.Join(f.rec, "tls.key.path"))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(keyPath), tmp), "the key was in the scratch home: %s", keyPath)
	assert.Empty(t, leftovers(t, tmp), "the key and the scratch home are removed on exit")

	overlay, err := os.ReadFile(filepath.Join(f.rec, "overlay.yaml"))
	require.NoError(t, err)
	// The whole overlay is compared, so the admitted agents are exactly those listed: an unapproved persona
	// stays refused by the gateway.
	assert.Equal(t, wantLocalOverlay, string(overlay))
	helm := f.callsTo(t, "helm")
	require.Len(t, helm, 3)
	assert.Equal(t, "helm\t-n\tdrydock-inference\tstatus\tdrydock", helm[0])
	assert.Equal(t, "helm\tget\tvalues\tdrydock\t-n\tdrydock-inference\t-o\tjson", helm[1], "the release's own user values, to see whether it holds a list")
	upgrade := strings.Split(helm[2], "\t")
	assert.Equal(t, []string{"helm", "upgrade", "drydock", filepath.Join(f.root, "charts", "drydock"), "--namespace", "drydock-inference",
		"--server-side=true", "--force-conflicts", "--reset-then-reuse-values", "-f"}, upgrade[:10])
	assert.NotContains(t, upgrade, "--install", "the stack must already be up")

	// The Secret is stored before the release names it, and the gateway is waited for after.
	var order []string
	for _, c := range f.calls(t) {
		switch {
		case strings.Contains(c, "kube-system\treplace"):
			order = append(order, "dns")
		case strings.Contains(c, "create\tsecret\ttls"):
			order = append(order, "secret")
		case strings.HasPrefix(c, "helm\tupgrade"):
			order = append(order, "upgrade")
		case strings.Contains(c, "rollout\tstatus"):
			order = append(order, "rollout")
		}
	}
	assert.Equal(t, []string{"dns", "secret", "upgrade", "rollout", "rollout"}, order)
}

func TestLocalGatewayCertificateRenewal(t *testing.T) {
	t.Parallel()
	type renewal struct {
		name   string
		chain  localChain
		old    bool // a single self-signed certificate, as before the CA was constrained
		issued bool
	}
	cases := []renewal{
		{name: "keeps a constrained chain valid for more than 30 days", chain: localChain{validFor: 90 * 24 * time.Hour}},
		{name: "replaces one that ends within 30 days", chain: localChain{validFor: 7 * 24 * time.Hour}, issued: true},
		{name: "replaces an old self-signed certificate", old: true, issued: true},
	}
	for _, bad := range badLocalChains {
		cases = append(cases, renewal{name: "replaces " + bad.name, chain: bad.chain, issued: true})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := localGatewayFixture(t)
			secret := filepath.Join(f.rec, "secret.pem")
			if tc.old {
				writeSecretCert(t, secret, 90*24*time.Hour)
			} else {
				chain, _, _, _ := tc.chain.issue(t)
				writeFile(t, secret, chain, 0o600)
			}
			res := f.run(t, "local-gateway.sh", nil, "LG_SECRET="+secret)
			require.Equal(t, 0, res.code, res.stderr)
			kubectl := strings.Join(f.callsTo(t, "kubectl"), "\n")
			assert.Equal(t, tc.issued, strings.Contains(kubectl, "create\tsecret\ttls"))
			assert.Equal(t, tc.issued, strings.Contains(kubectl, "delete\tsecret"))
			assert.Equal(t, tc.issued, strings.Contains(res.stderr, "issued a new certificate"))
			assert.Len(t, f.callsTo(t, "helm"), 3)
		})
	}
}

// TestLocalGatewaySeedsTheListOnce: the seven names are written only when the release holds no allowedAgents;
// a list it finds, whatever it holds, is left to the release, which keeps it (--reset-then-reuse-values).
func TestLocalGatewaySeedsTheListOnce(t *testing.T) {
	t.Parallel()
	const withoutList = `orchestration:
  enabled: true
  hostname: localhost
  tlsSecretRef: drydock-orchestration-tls
  publicPort: 18443
  filterImage: ` + fixtureFilterTag + `
  snapshotImage: ` + fixtureStoreTag + `
  allowedSubjects:
    - system:serviceaccount:kagent:drydock-orchestrator
`
	for _, tc := range []struct {
		name   string
		values string // what helm get values prints, "" for the stub's null
		want   string
		note   bool // the log line that says a list was left alone
	}{
		{name: "a release with no values at all", values: "null", want: wantLocalOverlay},
		{name: "a release with other values", values: `{"agents":{"mine":{}}}`, want: wantLocalOverlay},
		{name: "orchestration without a list", values: `{"orchestration":{"enabled":true}}`, want: wantLocalOverlay},
		{name: "an empty list", values: `{"orchestration":{"allowedAgents":[]}}`, want: wantLocalOverlay},
		{name: "a list that is not a list", values: `{"orchestration":{"allowedAgents":"sample"}}`, want: wantLocalOverlay},
		{name: "a list of the operator's own", values: `{"orchestration":{"allowedAgents":["my-persona"]}}`, want: withoutList, note: true},
		{name: "a list of two of the shipped names", values: `{"orchestration":{"allowedAgents":["sample","review"]}}`, want: withoutList, note: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := localGatewayFixture(t)
			res := f.run(t, "local-gateway.sh", nil, "LG_RELEASE_VALUES="+tc.values)
			require.Equal(t, 0, res.code, res.stderr)
			overlay, err := os.ReadFile(filepath.Join(f.rec, "overlay.yaml"))
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(overlay))
			assert.Equal(t, tc.note, strings.Contains(res.stderr, "leaving that list as it is"))
			assert.NotContains(t, res.stderr, "my-persona", "the names the release holds are not printed")
		})
	}

	t.Run("an unreadable release stops before the build and the upgrade", func(t *testing.T) {
		t.Parallel()
		f := localGatewayFixture(t)
		res := f.run(t, "local-gateway.sh", nil, "LG_VALUES_FAIL=1")
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "could not read the values of the drydock release")
		assert.NotContains(t, res.stderr, "LG-VALUES-CANARY", "Helm's own message is not printed")
		assert.Empty(t, f.callsTo(t, "docker"))
		assert.False(t, slices.ContainsFunc(f.callsTo(t, "helm"), func(c string) bool { return strings.HasPrefix(c, "helm\tupgrade") }))
	})
	t.Run("values that are not JSON stop the run", func(t *testing.T) {
		t.Parallel()
		f := localGatewayFixture(t)
		res := f.run(t, "local-gateway.sh", nil, "LG_RELEASE_VALUES={")
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "could not read allowedAgents")
		assert.Empty(t, f.callsTo(t, "docker"))
	})
}

func TestLocalGatewayRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
		env  []string
		code int
		want string
		// plant: a file the filter's build context would carry in, and whether git ignores it.
		plant   string
		ignored bool
		// reached: what ran before the refusal.
		docker, cluster bool
	}{
		{name: "an argument", args: []string{"extra"}, code: 2, want: "usage"},
		{name: "an untracked file in the filter's sources", plant: "internal/orchestration/planted.go", code: 1,
			want: "the orchestration filter's sources hold files git does not track"},
		{name: "an ignored file in the filter's sources", plant: "cmd/orchestration-filter/planted.go", ignored: true, code: 1,
			want: "cmd/orchestration-filter/planted.go"},
		{name: "an untracked file in a new package of the filter's", plant: "internal/orchestration/extra/planted.go", code: 1,
			want: "internal/orchestration/extra/planted.go"},
		{name: "an untracked file in the store's sources", plant: "internal/snapshotstore/planted.go", code: 1,
			want: "the snapshot store's sources hold files git does not track"},
		{name: "an ignored file in the store's sources", plant: "cmd/snapshot-store/planted.go", ignored: true, code: 1,
			want: "cmd/snapshot-store/planted.go"},
		{name: "a failed build", env: []string{"LG_BUILD_FAIL=1"}, code: 1, want: "docker build of the orchestration filter failed", docker: true, cluster: true},
		{name: "no release, before a build", env: []string{"LG_NO_RELEASE=1"}, code: 1, want: "the drydock release is not installed", cluster: true},
		{name: "a public Service", env: []string{"LG_SVC_TYPE=LoadBalancer"}, code: 1, want: "must stay private on port 443", docker: true, cluster: true},
		{name: "a store that does not roll out", env: []string{"LG_STORE_STUCK=1"}, code: 1, want: "the snapshot store did not roll out", docker: true, cluster: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := localGatewayFixture(t)
			commitFilterSources(t, f)
			if tc.plant != "" {
				f.write(t, tc.plant, "package planted\n")
				if tc.ignored {
					f.write(t, ".gitignore", "planted.go\n")
					gitRun(t, f.root, "add", ".gitignore")
					gitRun(t, f.root, "commit", "-q", "-m", "ignore")
				}
			}
			res := f.run(t, "local-gateway.sh", tc.args, tc.env...)
			assert.Equal(t, tc.code, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Equal(t, tc.docker, len(f.callsTo(t, "docker")) > 0)
			assert.Equal(t, tc.cluster, len(f.callsTo(t, "helm")) > 0)
			switch {
			case tc.name == "a failed build": // the DNS line comes before the build
				assert.NotContains(t, strings.Join(f.callsTo(t, "kubectl"), "\n"), "create\tsecret")
			case tc.name != "a public Service" && tc.name != "a store that does not roll out":
				assert.Empty(t, f.callsTo(t, "kubectl"))
				assert.False(t, slices.ContainsFunc(f.callsTo(t, "helm"), func(c string) bool { return strings.HasPrefix(c, "helm\tupgrade") }))
			}
		})
	}
}

// commitFilterSources commits the files the two images build from, as a clean checkout has them.
func commitFilterSources(t *testing.T, f *fixture) {
	t.Helper()
	for _, rel := range []string{"go.mod", "go.sum", "cmd/orchestration-filter/main.go", "internal/orchestration/filter.go",
		"cmd/snapshot-store/main.go", "internal/snapshotstore/store.go"} {
		f.write(t, rel, "// tracked\n")
	}
	gitRun(t, f.root, "add", "go.mod", "go.sum", "cmd", "internal")
	gitRun(t, f.root, "commit", "-q", "-m", "filter")
}

// TestLocalGatewayBuildsFromTrackedFiles: the filter's sources all tracked, a modified one included, the
// image is built.
func TestLocalGatewayBuildsFromTrackedFiles(t *testing.T) {
	t.Parallel()
	f := localGatewayFixture(t)
	commitFilterSources(t, f)
	f.write(t, "internal/orchestration/filter.go", "// modified, still tracked\n")
	res := f.run(t, "local-gateway.sh", nil)
	require.Equal(t, 0, res.code, res.stderr)
	assert.True(t, slices.ContainsFunc(f.callsTo(t, "docker"), func(c string) bool { return strings.HasPrefix(c, "docker\tbuild") }))
}

// TestLocalGatewayIssuanceFailureLeavesNothing: openssl failing after the CA and the server key exist stores
// no Secret, installs nothing and leaves no key behind.
func TestLocalGatewayIssuanceFailureLeavesNothing(t *testing.T) {
	t.Parallel()
	f := localGatewayFixture(t)
	tmp := shortTmp(t)
	require.NoError(t, os.MkdirAll(tmp, 0o700))
	res := f.run(t, "local-gateway.sh", nil, "TMPDIR="+tmp, "LG_OPENSSL_FAIL=1")
	assert.Equal(t, 1, res.code, res.stderr)
	assert.Contains(t, res.stderr, "could not issue the local gateway certificate")
	assert.True(t, slices.ContainsFunc(f.callsTo(t, "openssl"), func(c string) bool { return strings.Contains(c, "\t-CAkey\t") }),
		"it failed at the signing, after both keys were written")
	kubectl := strings.Join(f.callsTo(t, "kubectl"), "\n")
	assert.NotContains(t, kubectl, "delete\tsecret", "the old Secret stays")
	assert.NotContains(t, kubectl, "create\tsecret")
	assert.False(t, slices.ContainsFunc(f.callsTo(t, "helm"), func(c string) bool { return strings.HasPrefix(c, "helm\tupgrade") }))
	assert.NoFileExists(t, filepath.Join(f.rec, "tls.key"))
	assert.Empty(t, leftovers(t, tmp), "the CA key, the server key and the scratch home are removed on exit")
}

// TestLocalGatewayStoresTheServerKey: the key in the Secret is the server certificate's, not the CA's.
func TestLocalGatewayStoresTheServerKey(t *testing.T) {
	t.Parallel()
	f := localGatewayFixture(t)
	res := f.run(t, "local-gateway.sh", nil)
	require.Equal(t, 0, res.code, res.stderr)
	chain, err := os.ReadFile(filepath.Join(f.rec, "tls.crt"))
	require.NoError(t, err)
	certs := parseCertificates(t, chain)
	require.Len(t, certs, 2)
	keyPEM, err := os.ReadFile(filepath.Join(f.rec, "tls.key"))
	require.NoError(t, err)
	block, _ := pem.Decode(keyPEM)
	require.NotNil(t, block)
	var key crypto.Signer
	switch block.Type {
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		require.NoError(t, err)
		var ok bool
		key, ok = parsed.(crypto.Signer)
		require.True(t, ok)
	case "RSA PRIVATE KEY":
		parsed, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		require.NoError(t, err)
		key = parsed
	default:
		t.Fatalf("unexpected key block %s", block.Type)
	}
	pub, ok := key.Public().(interface{ Equal(crypto.PublicKey) bool })
	require.True(t, ok)
	assert.True(t, pub.Equal(certs[0].PublicKey), "the key is the server certificate's")
	assert.False(t, pub.Equal(certs[1].PublicKey), "the key is not the CA's")
}

// TestLocalGatewayCertificateWorksWithTheClients: the chain local-gateway.sh issues is one Go's TLS
// stack accepts for localhost with only the CA trusted, as the e2e suite, curl and the harnesses use it.
func TestLocalGatewayCertificateWorksWithTheClients(t *testing.T) {
	t.Parallel()
	f := localGatewayFixture(t)
	res := f.run(t, "local-gateway.sh", nil)
	require.Equal(t, 0, res.code, res.stderr)
	chain, err := os.ReadFile(filepath.Join(f.rec, "tls.crt"))
	require.NoError(t, err)
	certs := parseCertificates(t, chain)
	require.Len(t, certs, 2)
	roots := x509.NewCertPool()
	roots.AddCert(certs[1])
	_, err = certs[0].Verify(x509.VerifyOptions{DNSName: "127.0.0.1", Roots: roots})
	require.NoError(t, err)
	_, err = certs[0].Verify(x509.VerifyOptions{DNSName: "gateway.example.test", Roots: roots})
	require.Error(t, err, "the certificate names localhost only")
	// At most 398 days: what clients that cap server certificate lifetimes accept.
	assert.LessOrEqual(t, time.Until(certs[0].NotAfter), 398*24*time.Hour)
	assert.Greater(t, time.Until(certs[0].NotAfter), 30*24*time.Hour, "a fresh certificate is not renewed at once")
}

// TestLocalGatewayCAVouchesForNoOtherHost: a CA with the constraints local-gateway.sh sets cannot vouch for
// another host even when a client trusts it: the system's openssl verify and Go both refuse a server
// certificate for example.com that it signed, and accept one for localhost.
func TestLocalGatewayCAVouchesForNoOtherHost(t *testing.T) {
	t.Parallel()
	_, caPEM, ca, caKey := localChain{}.issue(t)
	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	writeFile(t, caFile, caPEM, 0o600)
	for _, tc := range []struct {
		name  string
		names []string
		ips   []net.IP
		ok    bool
	}{
		{"localhost", []string{"localhost"}, []net.IP{net.IPv4(127, 0, 0, 1)}, true},
		{"example.com", []string{"example.com"}, nil, false},
		{"api.anthropic.com", []string{"api.anthropic.com"}, nil, false},
		{"another loopback address", []string{"localhost"}, []net.IP{net.IPv4(127, 0, 0, 2)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := issueServer(t, ca, caKey, tc.names, tc.ips, 24*time.Hour)
			serverFile := filepath.Join(dir, tc.name+".pem")
			writeFile(t, serverFile, server, 0o600)
			out, err := exec.CommandContext(t.Context(), "/usr/bin/openssl", "verify", "-CAfile", caFile, serverFile).CombinedOutput() //nolint:gosec // the system's openssl, test files
			assert.Equal(t, tc.ok, err == nil, string(out))
			certs := parseCertificates(t, []byte(server))
			roots := x509.NewCertPool()
			roots.AddCert(ca)
			_, err = certs[0].Verify(x509.VerifyOptions{DNSName: tc.names[0], Roots: roots})
			assert.Equal(t, tc.ok, err == nil, "Go: %v", err)
		})
	}
}
