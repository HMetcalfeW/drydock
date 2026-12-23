package hack_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// registryStub is a curl that answers like cr.agentgateway.dev from files under $REC/reg: the anonymous
// token endpoint, then the manifest of NAME, whose body is NAME.body and whose Docker-Content-Digest
// header is NAME.digest. A file "down" makes every request fail to connect, NAME.missing makes the
// manifest a 404, and "noauth" makes the token endpoint fail. A manifest request without the bearer the
// token endpoint issued for that repository fails like a 401.
const registryStub = `hdr=""; out=""; url=""; auth=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -D) hdr="$2"; shift 2 ;;
    -o) out="$2"; shift 2 ;;
    -H) case "$2" in Authorization:*) auth="$2" ;; esac; shift 2 ;;
    --connect-timeout|--max-time|--retry|--max-filesize|--proto) shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
[ ! -e "$REC/reg/down" ] || { echo "curl: (7) Failed to connect" >&2; exit 7; }
case "$url" in
  https://cr.agentgateway.dev/v2/auth\?*)
    [ ! -e "$REC/reg/noauth" ] || { echo "curl: (22) 403" >&2; exit 22; }
    name="${url#*scope=repository:}"; name="${name%:pull}"
    printf '{"token":"anon-%s"}' "$name" > "$out"
    : > "$hdr" ;;
  https://cr.agentgateway.dev/v2/*/manifests/*)
    rest="${url#https://cr.agentgateway.dev/v2/}"; name="${rest%%/*}"
    [ "$auth" = "Authorization: Bearer anon-$name" ] || { echo "curl: (22) 401" >&2; exit 22; }
    [ ! -e "$REC/reg/$name.missing" ] || { echo "curl: (22) 404" >&2; exit 22; }
    cat "$REC/reg/$name.body" > "$out"
    printf 'HTTP/2 200\r\ncontent-type: application/vnd.oci.image.index.v1+json\r\n' > "$hdr"
    [ ! -s "$REC/reg/$name.digest" ] || printf 'docker-content-digest: %s\r\n' "$(cat "$REC/reg/$name.digest")" >> "$hdr"
    printf '\r\n' >> "$hdr" ;;
  *) echo "unexpected URL $url" >&2; exit 6 ;;
esac`

// registryImages maps each image the script resolves to the versions.env key that pins its digest.
var registryImages = map[string]string{
	"controller":   "AGENTGATEWAY_CONTROLLER_DIGEST",
	"agentgateway": "AGENTGATEWAY_PROXY_DIGEST",
}

// registry installs the curl stub, serves a synthetic index for each image and pins versions.env to the
// digests of those bodies, so a fixture starts in sync with the registry.
func (f *fixture) registry(t *testing.T) {
	t.Helper()
	f.stub(t, "curl", registryStub)
	for name, key := range registryImages {
		body := "{\"index\":\"" + name + "\"}\n"
		f.serve(t, name, body, "sha256:"+sha(body))
		f.setPin(t, key, "sha256:"+sha(body), false)
	}
}

// serve sets the body the stub registry returns for an image and the digest it claims for it (empty: no header).
func (f *fixture) serve(t *testing.T, name, body, digest string) {
	t.Helper()
	writeFile(t, filepath.Join(f.rec, "reg", name+".body"), body, 0o600)
	writeFile(t, filepath.Join(f.rec, "reg", name+".digest"), digest, 0o600)
}

func TestDriftAgentgatewayDigests(t *testing.T) {
	t.Parallel()
	staleBody := "{\"index\":\"rebuilt\"}\n"
	stale := "sha256:" + sha(staleBody)
	wrong := "sha256:" + strings.Repeat("a", 64)
	tests := []struct {
		name       string
		mutate     func(t *testing.T, f *fixture)
		wantCode   int
		wantStderr []string
		wantAbsent []string
	}{
		{name: "pins match the registry", wantStderr: []string{"no drift"}},
		{
			name: "controller digest is stale",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				f.serve(t, "controller", staleBody, stale)
			},
			wantCode: 1,
			wantStderr: []string{
				"cr.agentgateway.dev/controller:v", "is " + stale, "AGENTGATEWAY_CONTROLLER_DIGEST", "AGENTS.md, Versions, step 4",
			},
			wantAbsent: []string{"cr.agentgateway.dev/agentgateway:v", "no drift"},
		},
		{
			name: "proxy digest is stale",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				f.serve(t, "agentgateway", staleBody, stale)
			},
			wantCode:   1,
			wantStderr: []string{"cr.agentgateway.dev/agentgateway:v", "is " + stale, "AGENTGATEWAY_PROXY_DIGEST"},
			wantAbsent: []string{"cr.agentgateway.dev/controller:v", "no drift"},
		},
		{
			name: "a pin that is not the served digest",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				f.setPin(t, "AGENTGATEWAY_PROXY_DIGEST", wrong, false)
			},
			wantCode:   1,
			wantStderr: []string{"cr.agentgateway.dev/agentgateway:v", "AGENTGATEWAY_PROXY_DIGEST in install/versions.env is '" + wrong + "'"},
		},
		{
			name: "both stale are both reported",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				f.serve(t, "controller", staleBody, stale)
				f.serve(t, "agentgateway", staleBody, stale)
			},
			wantCode:   1,
			wantStderr: []string{"cr.agentgateway.dev/controller:v", "cr.agentgateway.dev/agentgateway:v"},
		},
		{
			name: "registry unreachable",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				writeFile(t, filepath.Join(f.rec, "reg", "down"), "", 0o600)
			},
			wantCode:   1,
			wantStderr: []string{"could not resolve cr.agentgateway.dev/controller:v", "not reported as current", "unverifiable"},
			wantAbsent: []string{"no drift"},
		},
		{
			name: "token endpoint refuses",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				writeFile(t, filepath.Join(f.rec, "reg", "noauth"), "", 0o600)
			},
			wantCode:   1,
			wantStderr: []string{"could not resolve cr.agentgateway.dev/agentgateway:v", "not reported as current"},
		},
		{
			name: "tag not found",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				writeFile(t, filepath.Join(f.rec, "reg", "controller.missing"), "", 0o600)
			},
			wantCode:   1,
			wantStderr: []string{"could not resolve cr.agentgateway.dev/controller:v"},
			wantAbsent: []string{"cr.agentgateway.dev/agentgateway:v"},
		},
		{
			name: "body does not hash to the header",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				// The header still names the pinned digest, but the body is not that content.
				pinned := "sha256:" + sha("{\"index\":\"controller\"}\n")
				f.serve(t, "controller", staleBody, pinned)
			},
			wantCode:   1,
			wantStderr: []string{"Docker-Content-Digest is 'sha256:", "but the body hashes to " + stale, "could not resolve cr.agentgateway.dev/controller:v"},
			wantAbsent: []string{"no drift"},
		},
		{
			name: "no digest header",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				f.serve(t, "agentgateway", "{\"index\":\"agentgateway\"}\n", "")
			},
			wantCode:   1,
			wantStderr: []string{"Docker-Content-Digest is '<none>'", "could not resolve cr.agentgateway.dev/agentgateway:v"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := driftFixture(t)
			if tc.mutate != nil {
				tc.mutate(t, f)
			}
			res := f.run(t, "drift.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			for _, s := range tc.wantStderr {
				assert.Contains(t, res.stderr, s)
			}
			for _, s := range tc.wantAbsent {
				assert.NotContains(t, res.stderr, s)
			}
		})
	}
}

// TestDriftAgentgatewayRequests pins what the script asks the registry: the pinned version's tag, the index
// media types, an anonymous token for exactly that repository, and no credential or configuration file.
func TestDriftAgentgatewayRequests(t *testing.T) {
	t.Parallel()
	f := driftFixture(t)
	version := parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))["AGENTGATEWAY_VERSION"]
	require.NotEmpty(t, version)
	res := f.run(t, "drift.sh", nil, "GITHUB_TOKEN=caller-secret", "ANTHROPIC_API_KEY=caller-secret")
	require.Equal(t, 0, res.code, res.stderr)

	calls := f.callsTo(t, "curl")
	require.Len(t, calls, 4, "a token and a manifest for each of two images")
	all := strings.Join(calls, "\n")
	for _, name := range []string{"controller", "agentgateway"} {
		assert.Contains(t, all, "https://cr.agentgateway.dev/v2/auth?service=cr.agentgateway.dev&scope=repository:"+name+":pull")
		assert.Contains(t, all, "https://cr.agentgateway.dev/v2/"+name+"/manifests/v"+version)
		assert.Contains(t, all, "Authorization: Bearer anon-"+name)
	}
	assert.Contains(t, all, "application/vnd.oci.image.index.v1+json")
	assert.Contains(t, all, "application/vnd.docker.distribution.manifest.list.v2+json")
	assert.NotContains(t, all, "caller-secret")
	for _, call := range calls {
		fields := strings.Split(call, "\t")
		assert.Equal(t, "-q", fields[1], "curl reads no configuration file: %s", call)
		assert.Contains(t, call, "--proto\t=https")
		assert.Contains(t, call, "--connect-timeout")
		assert.Contains(t, call, "--max-time")
	}
}

// TestDriftUpdateNeedsNoNetwork: --update only rewrites the export, so a registry that is down does not stop it.
func TestDriftUpdateNeedsNoNetwork(t *testing.T) {
	t.Parallel()
	f := driftFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(f.rec, "reg", "down"), nil, 0o600))
	res := f.run(t, "drift.sh", []string{"--update"})
	assert.Equal(t, 0, res.code, res.stderr)
	assert.Empty(t, f.callsTo(t, "curl"))
}
