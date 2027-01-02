package hack_test

import (
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptedCurl is a curl that answers its Nth call with line N of $REC/script, "EXIT CODE": the status curl
// exits with and the HTTP code it writes. The last line answers every later call. A success writes "payload"
// to the -o file.
const scriptedCurl = `out=""
while [ "$#" -gt 0 ]; do
  case "$1" in -o) out="$2"; shift ;; esac
  shift
done
n=0
[ ! -f "$REC/count" ] || read -r n < "$REC/count"
n=$((n + 1))
echo "$n" > "$REC/count"
line="$(sed -n "${n}p" "$REC/script")"
[ -n "$line" ] || line="$(tail -n 1 "$REC/script")"
rc="${line% *}"
printf '%s' "${line#* }"
[ "$rc" != 0 ] || printf '%s' payload > "$out"
exit "$rc"`

func retryFixture(t *testing.T, answers ...string) *fixture {
	t.Helper()
	f := newFixture(t)
	f.stub(t, "curl", scriptedCurl)
	f.stub(t, "sleep", "exit 0")
	writeFile(t, filepath.Join(f.rec, "script"), strings.Join(answers, "\n")+"\n", 0o600)
	return f
}

func sleeps(t *testing.T, f *fixture) []string {
	t.Helper()
	var out []string
	for _, call := range f.callsTo(t, "sleep") {
		out = append(out, strings.TrimPrefix(call, "sleep\t"))
	}
	return out
}

const fetchURL = "https://example.invalid/item"

func TestFetchGet(t *testing.T) {
	t.Parallel()
	type row struct {
		name       string
		answers    []string
		wantCode   int
		wantCalls  int
		wantSleeps []string
	}
	tests := []row{
		{name: "success at once", answers: []string{"0 200"}, wantCalls: 1},
		{name: "a second try succeeds", answers: []string{"22 522", "0 200"}, wantCalls: 2, wantSleeps: []string{"2"}},
		{name: "a fourth try succeeds", answers: []string{"7 000", "28 000", "56 200", "0 200"}, wantCalls: 4, wantSleeps: []string{"2", "4", "8"}},
		{name: "gives up after four tries", answers: []string{"22 503"}, wantCode: 22, wantCalls: 4, wantSleeps: []string{"2", "4", "8"}},
	}
	for _, code := range []string{"408", "429", "500", "502", "503", "504", "520", "522", "524"} {
		tests = append(tests, row{name: "HTTP " + code + " is tried again", answers: []string{"22 " + code, "0 200"}, wantCalls: 2, wantSleeps: []string{"2"}})
	}
	for _, exit := range []string{"5", "6", "7", "16", "18", "28", "35", "52", "55", "56", "92"} {
		tests = append(tests, row{name: "curl exit " + exit + " is tried again", answers: []string{exit + " 000", "0 200"}, wantCalls: 2, wantSleeps: []string{"2"}})
	}
	for _, code := range []string{"400", "401", "403", "404", "410", "501", "505"} {
		tests = append(tests, row{name: "HTTP " + code + " fails at once", answers: []string{"22 " + code, "0 200"}, wantCode: 22, wantCalls: 1})
	}
	// Over HTTP/2 some versions of curl exit with 56 for an answer of 400 or more: its code decides.
	tests = append(tests,
		row{name: "curl exit 56 with HTTP 404 fails at once", answers: []string{"56 404", "0 200"}, wantCode: 56, wantCalls: 1},
		row{name: "curl exit 56 with HTTP 522 is tried again", answers: []string{"56 522", "0 200"}, wantCalls: 2, wantSleeps: []string{"2"}})
	// A protocol refused, a write error, too many redirects, a bad certificate and a file over the size limit.
	for _, exit := range []string{"1", "23", "47", "60", "63"} {
		code, err := strconv.Atoi(exit)
		require.NoError(t, err)
		tests = append(tests, row{name: "curl exit " + exit + " fails at once", answers: []string{exit + " 000", "0 200"}, wantCode: code, wantCalls: 1})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := retryFixture(t, tc.answers...)
			out := filepath.Join(f.root, "out")
			res := f.bash(t, `fetch_get "$2" -o "$3" -H 'Authorization: Bearer synthetic-canary'`, fetchURL, out)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Len(t, f.callsTo(t, "curl"), tc.wantCalls)
			assert.Equal(t, tc.wantSleeps, sleeps(t, f))
			assert.Equal(t, len(tc.wantSleeps), strings.Count(res.stderr, "; retry "), "one line for each retry: %s", res.stderr)
			assert.NotContains(t, res.stderr, "synthetic-canary", "no header in the output")
			if tc.wantCode != 0 {
				assert.Contains(t, res.stderr, "GET "+fetchURL+" failed", "the failure names the URL")
				assert.NoFileExists(t, out)
			} else {
				assert.FileExists(t, out)
			}
		})
	}

	t.Run("every try is bounded and HTTPS only", func(t *testing.T) {
		t.Parallel()
		f := retryFixture(t, "0 200")
		res := f.bash(t, `fetch_get "$2" -o "$3"`, fetchURL, filepath.Join(f.root, "out"))
		require.Equal(t, 0, res.code, res.stderr)
		calls := f.callsTo(t, "curl")
		require.Len(t, calls, 1)
		assert.True(t, strings.HasPrefix(calls[0], "curl\t-q\t"), calls[0])
		for _, want := range []string{
			"--proto\t=https", "--proto-redir\t=https", "--connect-timeout\t10", "--max-time\t600",
			"--speed-limit\t1024", "--speed-time\t30",
		} {
			assert.Contains(t, calls[0], want)
		}
		assert.NotContains(t, calls[0], "--retry")
	})

	t.Run("no new try two minutes after the first", func(t *testing.T) {
		t.Parallel()
		f := retryFixture(t, "28 000")
		res := f.bash(t, `sleep() { SECONDS=$((SECONDS + 200)); }; fetch_get "$2" -o "$3"`, fetchURL, filepath.Join(f.root, "out"))
		assert.Equal(t, 28, res.code, res.stderr)
		assert.Len(t, f.callsTo(t, "curl"), 2)
	})

	t.Run("the caller's environment does not set the number of tries", func(t *testing.T) {
		t.Parallel()
		f := retryFixture(t, "7 000")
		f.pre = []string{"FETCH_TRIES=50"}
		res := f.bash(t, `fetch_get "$2" -o "$3"`, fetchURL, filepath.Join(f.root, "out"))
		assert.Equal(t, 7, res.code, res.stderr)
		assert.Len(t, f.callsTo(t, "curl"), 4)
	})
}

func TestFetchVerifiedRetries(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		answers   []string
		hex       string
		wantCode  int
		wantCalls int
		wantErr   string
	}{
		{name: "a second try succeeds", answers: []string{"22 522", "0 200"}, hex: sha("payload"), wantCalls: 2},
		{name: "gives up after four tries", answers: []string{"7 000"}, hex: sha("payload"), wantCode: 1, wantCalls: 4, wantErr: "download failed: " + fetchURL},
		{name: "a 404 is not tried again", answers: []string{"22 404"}, hex: sha("payload"), wantCode: 1, wantCalls: 1, wantErr: "download failed: " + fetchURL},
		{name: "a wrong checksum is not tried again", answers: []string{"0 200"}, hex: sha("other"), wantCode: 1, wantCalls: 1, wantErr: "sha256 mismatch for " + fetchURL},
		{name: "a wrong checksum after a retry stops there", answers: []string{"28 000", "0 200"}, hex: sha("other"), wantCode: 1, wantCalls: 2, wantErr: "sha256 mismatch for " + fetchURL},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := retryFixture(t, tc.answers...)
			dest := filepath.Join(f.root, "out", "item")
			res := f.bash(t, `fetch_verified "$2" "$3" "$4"`, fetchURL, dest, tc.hex)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantErr)
			assert.Len(t, f.callsTo(t, "curl"), tc.wantCalls)
			_, err := os.Stat(dest)
			assert.Equal(t, tc.wantCode == 0, err == nil, "destination presence")
			left, err := filepath.Glob(filepath.Join(f.root, ".cache", "fetch.*"))
			require.NoError(t, err)
			assert.Empty(t, left, "no temp download left in .cache")
		})
	}
}

// TestFetchVerifiedAgainstAServer runs the host's curl against a local TLS server, so what fetch_get reads
// from curl (its exit status and HTTP code) is what curl really gives.
func TestFetchVerifiedAgainstAServer(t *testing.T) {
	t.Parallel()
	ok := func(w http.ResponseWriter) { _, _ = w.Write([]byte("payload")) }
	status := func(code int) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { w.WriteHeader(code) }
	}
	// The body ends before the length the header declared: a transfer cut in the middle.
	cut := func(w http.ResponseWriter) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("pay"))
	}
	plain := func(w http.ResponseWriter) {
		w.Header().Set("Location", "http://127.0.0.1:1/item")
		w.WriteHeader(http.StatusFound)
	}
	tests := []struct {
		name         string
		answers      []func(http.ResponseWriter) // the last answers every later request
		http2        bool
		wantCode     int
		wantRequests int32
		wantErr      string
	}{
		{name: "522 then the file", answers: []func(http.ResponseWriter){status(522), ok}, wantRequests: 2, wantErr: "HTTP 522); retry 1 of 3"},
		{name: "a cut transfer then the file", answers: []func(http.ResponseWriter){cut, ok}, wantRequests: 2, wantErr: "exit 18 from curl"},
		{name: "503 every time", answers: []func(http.ResponseWriter){status(503)}, wantCode: 1, wantRequests: 4, wantErr: "download failed"},
		{name: "404", answers: []func(http.ResponseWriter){status(404), ok}, wantCode: 1, wantRequests: 1, wantErr: "HTTP 404"},
		{name: "404 over HTTP/2", http2: true, answers: []func(http.ResponseWriter){status(404), ok}, wantCode: 1, wantRequests: 1, wantErr: "HTTP 404"},
		{name: "a redirect to plain HTTP", answers: []func(http.ResponseWriter){plain, ok}, wantCode: 1, wantRequests: 1, wantErr: "exit 1 from curl"},
		{name: "other bytes", answers: []func(http.ResponseWriter){func(w http.ResponseWriter) { _, _ = w.Write([]byte("tampered")) }, ok}, wantCode: 1, wantRequests: 1, wantErr: "sha256 mismatch"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tc.http2, r.ProtoMajor == 2, r.Proto)
				n := int(requests.Add(1))
				tc.answers[min(n, len(tc.answers))-1](w)
			}))
			srv.EnableHTTP2 = tc.http2
			srv.StartTLS()
			t.Cleanup(srv.Close)
			f := newFixture(t)
			f.stub(t, "sleep", "exit 0")
			ca := filepath.Join(f.rec, "ca.pem")
			writeFile(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})), 0o600)
			f.pre = []string{"CURL_CA_BUNDLE=" + ca}
			dest := filepath.Join(f.root, "out", "item")
			res := f.bash(t, `fetch_verified "$2" "$3" "$4"`, srv.URL+"/item", dest, sha("payload"))
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Equal(t, tc.wantRequests, requests.Load(), res.stderr)
			assert.Contains(t, res.stderr, tc.wantErr)
			if tc.wantCode == 0 {
				assert.Equal(t, "payload", readFileString(t, dest), "a new try replaces what the last one wrote")
			} else {
				assert.NoFileExists(t, dest)
			}
		})
	}

	t.Run("nothing listens", func(t *testing.T) {
		t.Parallel()
		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		url := "https://" + l.Addr().String() + "/item"
		require.NoError(t, l.Close())
		f := newFixture(t)
		f.stub(t, "sleep", "exit 0")
		res := f.bash(t, `fetch_verified "$2" "$3" "$4"`, url, filepath.Join(f.root, "out"), sha("payload"))
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Len(t, sleeps(t, f), 3)
		assert.Contains(t, res.stderr, "exit 7 from curl")
	})
}

// TestOnlyGetsAreRetried: fetch_get runs nothing but curl, so no apply, install or upgrade can go through it.
// This pins who calls it and that no caller, and no other curl, asks for a retry of a request that sends a body.
func TestOnlyGetsAreRetried(t *testing.T) {
	t.Parallel()
	sends := regexp.MustCompile(`\s(-X|--request|-d|--data[a-z-]*|--json|-F|--form[a-z-]*|-T|--upload-file)(\s|=)`)
	scripts, err := filepath.Glob(filepath.Join(repoRoot(t), "hack", "*.sh"))
	require.NoError(t, err)
	require.NotEmpty(t, scripts)
	var callers []string
	for _, path := range scripts {
		for _, line := range strings.Split(readFileString(t, path), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "#") {
				continue
			}
			assert.NotContains(t, trimmed, "--retry", "%s: fetch_get is the one retry of a download", filepath.Base(path))
			if !strings.Contains(trimmed, "fetch_get ") {
				continue
			}
			callers = append(callers, filepath.Base(path))
			assert.NotRegexp(t, sends, trimmed, "%s", filepath.Base(path))
		}
	}
	assert.Equal(t, []string{"aws.sh", "crd-schemas.sh", "drift.sh", "lib.sh"}, callers)
}
