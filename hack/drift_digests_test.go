package hack_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// registryStub is a curl that answers like cr.agentgateway.dev and ghcr.io from files under $REC/reg: the
// anonymous token endpoint of each, then the manifest of repository PATH, whose body is KEY.body and whose
// Docker-Content-Digest header is KEY.digest, with KEY the PATH with "_" for "/". A file "down" makes every
// request fail to connect, KEY.missing makes the manifest a 404, and "noauth" makes a token endpoint fail.
// "down-HOST", "noauth-HOST" and "notoken-HOST" (an answer with no token) do so for one registry. A
// manifest request without the bearer the token endpoint issued for that repository fails like a 401.
const registryStub = `hdr=""; out=""; url=""; auth=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -D) hdr="$2"; shift 2 ;;
    -o) out="$2"; shift 2 ;;
    -H) case "$2" in Authorization:*) auth="$2" ;; esac; shift 2 ;;
    --connect-timeout|--max-time|--max-filesize|--proto|--proto-redir|--speed-limit|--speed-time|-w) shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
host="${url#https://}"; host="${host%%/*}"
if [ -e "$REC/reg/flaky" ]; then rm "$REC/reg/flaky"; printf 522; exit 22; fi
if [ -e "$REC/reg/down" ] || [ -e "$REC/reg/down-$host" ]; then echo "curl: (7) Failed to connect" >&2; exit 7; fi
case "$url" in
  https://cr.agentgateway.dev/v2/auth\?* | https://ghcr.io/token\?*)
    if [ -e "$REC/reg/noauth" ] || [ -e "$REC/reg/noauth-$host" ]; then echo "curl: (22) 403" >&2; exit 22; fi
    name="${url#*scope=repository:}"; name="${name%:pull}"
    if [ -e "$REC/reg/notoken-$host" ]; then echo '{}' > "$out"; else printf '{"token":"anon-%s"}' "$name" > "$out"; fi
    : > "$hdr" ;;
  https://cr.agentgateway.dev/v2/*/manifests/* | https://ghcr.io/v2/*/manifests/*)
    rest="${url#https://*/v2/}"; name="${rest%/manifests/*}"
    key="$(printf '%s' "$name" | tr / _)"
    [ "$auth" = "Authorization: Bearer anon-$name" ] || { echo "curl: (22) 401" >&2; exit 22; }
    [ ! -e "$REC/reg/$key.missing" ] || { echo "curl: (22) 404" >&2; printf 404; exit 22; }
    cat "$REC/reg/$key.body" > "$out"
    printf 'HTTP/2 200\r\ncontent-type: application/vnd.oci.image.index.v1+json\r\n' > "$hdr"
    [ ! -s "$REC/reg/$key.digest" ] || printf 'docker-content-digest: %s\r\n' "$(cat "$REC/reg/$key.digest")" >> "$hdr"
    printf '\r\n' >> "$hdr" ;;
  *) echo "unexpected URL $url" >&2; exit 6 ;;
esac`

// registryImages maps each image the script resolves to the versions.env key that pins its digest.
var registryImages = map[string]string{
	"controller":   "AGENTGATEWAY_CONTROLLER_DIGEST",
	"agentgateway": "AGENTGATEWAY_PROXY_DIGEST",
}

// registry installs the curl stub, serves a synthetic answer for each agentgateway image and each reference
// of the record, and sets versions.env and the record to the digests of those bodies, so a fixture starts in
// sync with the registries.
func (f *fixture) registry(t *testing.T) {
	t.Helper()
	f.stub(t, "curl", registryStub)
	f.stub(t, "sleep", "exit 0") // a registry that is down is tried again after a pause
	for name, key := range registryImages {
		body := "{\"index\":\"" + name + "\"}\n"
		f.serve(t, name, body, "sha256:"+sha(body))
		f.setPin(t, key, "sha256:"+sha(body), false)
	}
	for ref := range ociRecord(t, f.recordPath()) {
		body := servedBody(ref)
		f.serve(t, repositoryOf(ref), body, "sha256:"+sha(body))
		f.editRecord(t, ref, ref+" sha256:"+sha(body))
	}
}

// shortRecord keeps three of the record's lines: the curl stub makes a check of every line slow.
func (f *fixture) shortRecord(t *testing.T) {
	t.Helper()
	versions := parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))
	record := ociRecord(t, f.recordPath())
	var out strings.Builder
	for _, ref := range []string{
		"cr.agentgateway.dev/charts/agentgateway:v" + versions["AGENTGATEWAY_VERSION"],
		"ghcr.io/kagent-dev/kagent/controller:" + versions["KAGENT_VERSION"],
		"ghcr.io/kagent-dev/substrate/helm/substrate:" + versions["SUBSTRATE_VERSION"],
	} {
		require.Contains(t, record, ref)
		out.WriteString(ref + " " + record[ref] + "\n")
	}
	writeFile(t, f.recordPath(), out.String(), 0o600)
}

func servedBody(ref string) string { return "{\"ref\":\"" + ref + "\"}\n" }

// repositoryOf is the repository path of registry/path:tag.
func repositoryOf(ref string) string {
	_, rest, _ := strings.Cut(ref, "/")
	path, _, _ := strings.Cut(rest, ":")
	return path
}

// serve sets the body the stub registry returns for a repository and the digest it claims for it (empty:
// no header).
func (f *fixture) serve(t *testing.T, path, body, digest string) {
	t.Helper()
	key := strings.ReplaceAll(path, "/", "_")
	writeFile(t, filepath.Join(f.rec, "reg", key+".body"), body, 0o600)
	writeFile(t, filepath.Join(f.rec, "reg", key+".digest"), digest, 0o600)
}

func TestDriftRecordedDigests(t *testing.T) {
	t.Parallel()
	versions := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	chart := "ghcr.io/kagent-dev/substrate/helm/substrate:" + versions["SUBSTRATE_VERSION"]
	image := "ghcr.io/kagent-dev/kagent/controller:" + versions["KAGENT_VERSION"]
	gatewayChart := "cr.agentgateway.dev/charts/agentgateway:v" + versions["AGENTGATEWAY_VERSION"]
	movedBody := "{\"moved\":true}\n"
	moved := "sha256:" + sha(movedBody)
	move := func(ref string) func(t *testing.T, f *fixture) {
		return func(t *testing.T, f *fixture) {
			t.Helper()
			f.serve(t, repositoryOf(ref), movedBody, moved)
		}
	}
	mark := func(name string) func(t *testing.T, f *fixture) {
		return func(t *testing.T, f *fixture) {
			t.Helper()
			writeFile(t, filepath.Join(f.rec, "reg", name), "", 0o600)
		}
	}
	movedLine := func(ref string) string {
		return ref + " is " + moved + ", but install/oci-digests.txt records 'sha256:" + sha(servedBody(ref)) + "'"
	}
	tests := []struct {
		name       string
		mutate     func(t *testing.T, f *fixture)
		wantStderr []string
	}{
		{name: "a chart tag moved", mutate: move(chart), wantStderr: []string{movedLine(chart), "a tag moved upstream"}},
		{name: "a moved tag and a drifted export are both reported", mutate: func(t *testing.T, f *fixture) {
			t.Helper()
			move(chart)(t, f)
			writeFile(t, filepath.Join(f.rec, "fake", "install.sh"), "helm upgrade kagent --version 1.0.2\n", 0o600)
		}, wantStderr: []string{movedLine(chart), "a tag moved upstream", "install/kagent-export has drifted"}},
		{name: "a CLI that fails does not hide a moved tag", mutate: func(t *testing.T, f *fixture) {
			t.Helper()
			move(chart)(t, f)
			f.stub(t, "kagent", "exit 1")
		}, wantStderr: []string{movedLine(chart), "kagent install --dry-run failed"}},
		{name: "an image tag moved", mutate: move(image), wantStderr: []string{movedLine(image)}},
		{name: "a gateway chart tag moved", mutate: move(gatewayChart), wantStderr: []string{movedLine(gatewayChart)}},
		{name: "ghcr.io does not answer", mutate: mark("down-ghcr.io"),
			wantStderr: []string{"could not resolve " + chart + "; not reported as current", "could not resolve " + image}},
		{name: "ghcr.io refuses a token", mutate: mark("noauth-ghcr.io"), wantStderr: []string{"could not resolve " + image}},
		{name: "ghcr.io answers with no token", mutate: mark("notoken-ghcr.io"),
			wantStderr: []string{"ghcr.io gave no pull token for kagent-dev/substrate/helm/substrate", "could not resolve " + chart}},
		{name: "a tag is gone", mutate: mark("kagent-dev_kagent_controller.missing"), wantStderr: []string{"could not resolve " + image}},
		{name: "another registry", mutate: func(t *testing.T, f *fixture) {
			t.Helper()
			f.editRecord(t, image, "registry.example.com/a:1 "+moved)
		}, wantStderr: []string{"no anonymous token endpoint is known for the registry 'registry.example.com'"}},
		{name: "an empty record", mutate: func(t *testing.T, f *fixture) {
			t.Helper()
			writeFile(t, f.recordPath(), "# nothing\n", 0o600)
		}, wantStderr: []string{"install/oci-digests.txt records nothing"}},
		{name: "no record", mutate: func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(f.recordPath()))
		}, wantStderr: []string{"install/oci-digests.txt is missing"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := driftFixture(t)
			tc.mutate(t, f)
			res := f.run(t, "drift.sh", nil)
			assert.Equal(t, 1, res.code, res.stderr)
			for _, s := range tc.wantStderr {
				assert.Contains(t, res.stderr, s)
			}
			assert.NotContains(t, res.stderr, "no drift")
		})
	}
}

func TestDriftUpdateDigests(t *testing.T) {
	t.Parallel()
	versions := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	chart := "ghcr.io/kagent-dev/substrate/helm/substrate:" + versions["SUBSTRATE_VERSION"]
	movedBody := "{\"moved\":true}\n"
	read := func(t *testing.T, f *fixture) string {
		t.Helper()
		return readFileString(t, f.recordPath())
	}

	t.Run("nothing moved", func(t *testing.T) {
		t.Parallel()
		f := fullDriftFixture(t)
		before := read(t, f)
		require.NoError(t, os.Remove(filepath.Join(f.stubs, "kagent")))
		res := f.run(t, "drift.sh", []string{"--update-digests"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "install/oci-digests.txt is unchanged")
		assert.Equal(t, before, read(t, f))
	})

	t.Run("a moved tag is rewritten and shown", func(t *testing.T) {
		t.Parallel()
		f := fullDriftFixture(t)
		before := read(t, f)
		f.serve(t, repositoryOf(chart), movedBody, "sha256:"+sha(movedBody))
		res := f.run(t, "drift.sh", []string{"--update-digests"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "updated install/oci-digests.txt")
		assert.Contains(t, res.stdout, "+"+chart+" sha256:"+sha(movedBody))
		assert.Equal(t, strings.Replace(before, sha(servedBody(chart)), sha(movedBody), 1), read(t, f))
		info, err := os.Stat(f.recordPath())
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
		again := f.run(t, "drift.sh", nil)
		assert.Equal(t, 0, again.code, again.stderr)
	})

	t.Run("a new record lists every pinned reference", func(t *testing.T) {
		t.Parallel()
		f := fullDriftFixture(t)
		before := read(t, f)
		require.NoError(t, os.Remove(f.recordPath()))
		res := f.run(t, "drift.sh", []string{"--update-digests"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, before, read(t, f), "the same header and references as the committed record")
	})

	t.Run("an unresolved reference leaves the record alone", func(t *testing.T) {
		t.Parallel()
		f := fullDriftFixture(t)
		before := read(t, f)
		f.serve(t, "charts/agentgateway", movedBody, "sha256:"+sha(movedBody))
		writeFile(t, filepath.Join(f.rec, "reg", "down-ghcr.io"), "", 0o600)
		res := f.run(t, "drift.sh", []string{"--update-digests"})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "install/oci-digests.txt is unchanged")
		assert.Contains(t, res.stderr, "could not resolve ghcr.io/")
		assert.Equal(t, before, read(t, f))
	})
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
	record := ociRecord(t, f.recordPath())
	require.Len(t, calls, 2*(len(record)+2), "a token and a manifest for each recorded reference and the two images")
	all := strings.Join(calls, "\n")
	for ref := range record {
		registry, rest, _ := strings.Cut(ref, "/")
		path, tag, _ := strings.Cut(rest, ":")
		token := "https://ghcr.io/token?service=ghcr.io&scope=repository:" + path + ":pull"
		if registry == "cr.agentgateway.dev" {
			token = "https://cr.agentgateway.dev/v2/auth?service=cr.agentgateway.dev&scope=repository:" + path + ":pull"
		}
		assert.Contains(t, all, token)
		assert.Contains(t, all, "https://"+registry+"/v2/"+path+"/manifests/"+tag)
		assert.Contains(t, all, "Authorization: Bearer anon-"+path)
	}
	assert.Contains(t, all, "application/vnd.oci.image.manifest.v1+json", "a chart is an image manifest")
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

// TestDriftRegistryRetries: one bad answer of a registry does not fail the check. A registry that stays down
// is tried four times for the first reference and once for each later one, so the check ends in minutes; a
// manifest that is not there is asked for once.
func TestDriftRegistryRetries(t *testing.T) {
	t.Parallel()
	t.Run("one 522 is tried again", func(t *testing.T) {
		t.Parallel()
		f := driftFixture(t)
		writeFile(t, filepath.Join(f.rec, "reg", "flaky"), "", 0o600)
		res := f.run(t, "drift.sh", nil)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, 1, strings.Count(res.stderr, "; retry "), res.stderr)
		calls := f.callsTo(t, "curl")
		assert.Len(t, calls, 2*(len(ociRecord(t, f.recordPath()))+2)+1)
		assert.Equal(t, calls[0], calls[1], "the same request again")
	})
	t.Run("a registry that is down", func(t *testing.T) {
		t.Parallel()
		f := driftFixture(t)
		writeFile(t, filepath.Join(f.rec, "reg", "down"), "", 0o600)
		res := f.run(t, "drift.sh", nil)
		assert.Equal(t, 1, res.code, res.stderr)
		// One token request per reference and image, and three more tries of the first.
		assert.Len(t, f.callsTo(t, "curl"), len(ociRecord(t, f.recordPath()))+2+3)
		assert.Len(t, f.callsTo(t, "sleep"), 3)
		assert.Contains(t, res.stderr, "GET https://cr.agentgateway.dev/v2/auth?")
		assert.NotContains(t, res.stderr, "Bearer")
	})
	t.Run("a manifest that is not there", func(t *testing.T) {
		t.Parallel()
		f := driftFixture(t)
		writeFile(t, filepath.Join(f.rec, "reg", "controller.missing"), "", 0o600)
		res := f.run(t, "drift.sh", nil)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Empty(t, f.callsTo(t, "sleep"))
		assert.Equal(t, 1, strings.Count(strings.Join(f.callsTo(t, "curl"), "\n"), "/v2/controller/manifests/"))
	})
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
