package hack_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixtureFilterID is the image ID the docker stub reports for drydock/orchestration-filter:dev.
const fixtureFilterID = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fixtureFilterTag is the tag local-gateway.sh derives from it.
const fixtureFilterTag = "drydock/orchestration-filter:dev-0123456789ab"

// localGatewayKubectlStub serves local-gateway.sh: the TLS Secret is the file LG_SECRET (absent when
// unset), `create secret tls` copies the chain to tls.crt and the key's path to tls.key.path in the recorder
// directory, and the Gateway, HTTPRoute and Service are ready and private.
const localGatewayKubectlStub = `case " $* " in
  *" get secret drydock-orchestration-tls "*)
    [ -n "${LG_SECRET:-}" ] || { echo 'Error from server (NotFound): secrets "drydock-orchestration-tls" not found' >&2; exit 1; }
    cat "$LG_SECRET" ;;
  *" delete secret drydock-orchestration-tls --ignore-not-found "*) ;;
  *" create secret tls drydock-orchestration-tls "*)
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --cert) cp "$2" "$REC/tls.crt" ;;
        --key) printf '%s\n' "$2" > "$REC/tls.key.path"; [ -s "$2" ] || exit 70 ;;
      esac
      shift
    done ;;
  *" rollout status deployment/orchestration-filter "*) ;;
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
	f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
	f.trusted(t, "kubectl", localGatewayKubectlStub)
	f.trusted(t, "helm", `case " $* " in
  *" status drydock "*) [ -z "${LG_NO_RELEASE:-}" ] || { echo 'Error: release: not found' >&2; exit 1; } ;;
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
	f.stub(t, "docker", `case "$1" in
  build) [ -z "${LG_BUILD_FAIL:-}" ] || exit 1 ;;
  image) echo '`+fixtureFilterID+`' ;;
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
  allowedSubjects:
    - system:serviceaccount:kagent:drydock-orchestrator
  allowedAgents:
    - sample
    - review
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
	f := localGatewayFixture(t)
	tmp := shortTmp(t)
	require.NoError(t, os.MkdirAll(tmp, 0o700))
	res := f.run(t, "local-gateway.sh", nil, "TMPDIR="+tmp)
	require.Equal(t, 0, res.code, res.stderr)
	assert.Contains(t, res.stderr, "the orchestration gateway is ready")

	docker := f.callsTo(t, "docker")
	require.Len(t, docker, 3)
	assert.Equal(t, "docker\tbuild\t--provenance=false\t--sbom=false\t-q\t-t\tdrydock/orchestration-filter:dev\t-f\t"+
		filepath.Join(f.root, "images", "orchestration-filter", "Dockerfile")+"\t"+f.root, docker[0])
	assert.Equal(t, "docker\ttag\tdrydock/orchestration-filter:dev\t"+fixtureFilterTag, docker[2])
	assert.Contains(t, f.callsTo(t, "kind"), "kind\tload\tdocker-image\t"+fixtureFilterTag+"\t--name\tdrydock")
	for _, tool := range []string{"docker", "kind"} {
		// The fixture's own .test-env names a KUBECONFIG; the script's generated one is in the scratch home.
		for _, env := range f.childEnvs(t, tool) {
			assert.NotContains(t, env["KUBECONFIG"], "drydock-home.", "%s needs no cluster credentials", tool)
		}
	}

	// The Secret: a server certificate for localhost and 127.0.0.1, then the CA that signed it.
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
	assert.Equal(t, wantLocalOverlay, string(overlay))
	helm := f.callsTo(t, "helm")
	require.Len(t, helm, 2)
	assert.Equal(t, "helm\t-n\tdrydock-inference\tstatus\tdrydock", helm[0])
	upgrade := strings.Split(helm[1], "\t")
	assert.Equal(t, []string{"helm", "upgrade", "drydock", filepath.Join(f.root, "charts", "drydock"), "--namespace", "drydock-inference",
		"--server-side=true", "--force-conflicts", "--reset-then-reuse-values", "-f"}, upgrade[:10])
	assert.NotContains(t, upgrade, "--install", "the stack must already be up")

	// The Secret is stored before the release names it, and the gateway is waited for after.
	var order []string
	for _, c := range f.calls(t) {
		switch {
		case strings.Contains(c, "create\tsecret\ttls"):
			order = append(order, "secret")
		case strings.HasPrefix(c, "helm\tupgrade"):
			order = append(order, "upgrade")
		case strings.Contains(c, "rollout\tstatus"):
			order = append(order, "rollout")
		}
	}
	assert.Equal(t, []string{"secret", "upgrade", "rollout"}, order)
}

func TestLocalGatewayCertificateRenewal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		validFor time.Duration
		issued   bool
	}{
		{"keeps a certificate valid for more than 30 days", 90 * 24 * time.Hour, false},
		{"replaces one that ends within 30 days", 7 * 24 * time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := localGatewayFixture(t)
			secret := filepath.Join(f.rec, "secret.pem")
			writeSecretCert(t, secret, tc.validFor)
			res := f.run(t, "local-gateway.sh", nil, "LG_SECRET="+secret)
			require.Equal(t, 0, res.code, res.stderr)
			kubectl := strings.Join(f.callsTo(t, "kubectl"), "\n")
			assert.Equal(t, tc.issued, strings.Contains(kubectl, "create\tsecret\ttls"))
			assert.Equal(t, tc.issued, strings.Contains(kubectl, "delete\tsecret"))
			assert.Equal(t, tc.issued, strings.Contains(res.stderr, "issued a new certificate"))
			assert.Len(t, f.callsTo(t, "helm"), 2)
		})
	}
}

func TestLocalGatewayRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		env  []string
		code int
		want string
		// reached: what ran before the refusal.
		docker, cluster bool
	}{
		{name: "an argument", args: []string{"extra"}, code: 2, want: "usage"},
		{name: "a failed build", env: []string{"LG_BUILD_FAIL=1"}, code: 1, want: "docker build of the orchestration filter failed", docker: true, cluster: true},
		{name: "no release, before a build", env: []string{"LG_NO_RELEASE=1"}, code: 1, want: "the drydock release is not installed", cluster: true},
		{name: "a public Service", env: []string{"LG_SVC_TYPE=LoadBalancer"}, code: 1, want: "must stay private on port 443", docker: true, cluster: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := localGatewayFixture(t)
			res := f.run(t, "local-gateway.sh", tc.args, tc.env...)
			assert.Equal(t, tc.code, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Equal(t, tc.docker, len(f.callsTo(t, "docker")) > 0)
			assert.Equal(t, tc.cluster, len(f.callsTo(t, "helm")) > 0)
			if tc.name != "a public Service" {
				assert.Empty(t, f.callsTo(t, "kubectl"))
				assert.False(t, slices.ContainsFunc(f.callsTo(t, "helm"), func(c string) bool { return strings.HasPrefix(c, "helm\tupgrade") }))
			}
		})
	}
}

// TestLocalGatewayCertificateWorksWithTheClients: the chain local-gateway.sh issues is one Go's TLS
// stack accepts for localhost with only the CA trusted, as the e2e suite, curl and the harnesses use it.
func TestLocalGatewayCertificateWorksWithTheClients(t *testing.T) {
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
