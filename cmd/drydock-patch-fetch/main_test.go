package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/patch"
)

const (
	bearer = "fixture.bearer-value"
	header = `{"Authorization":"Bearer ` + bearer + `"}` + "\n"
	base   = "0123456789abcdef0123456789abcdef01234567"
	// canary is a line of the patch: it belongs in the file and nowhere else.
	canary = "canary-line-of-the-patch"
)

// section is the diff of a new file named name, which git would have to quote where quoted says so.
func section(name, content string) string {
	a, b := "a/"+name, "b/"+name
	if strings.ContainsAny(name, `\`) {
		a, b = `"`+a+`"`, `"`+b+`"`
	}
	return fmt.Sprintf("diff --git %s %s\nnew file mode 100644\nindex %s..%s\n--- /dev/null\n+++ %s\n@@ -0,0 +1 @@\n+%s\n",
		a, b, strings.Repeat("0", 40), strings.Repeat("2", 40), b, content)
}

func frame(commit, body string) string {
	return fmt.Sprintf("-----BEGIN DRYDOCK PATCH-----\nbase %s\nbytes %d\nsha256 %x\n\n%s-----END DRYDOCK PATCH-----\n",
		commit, len(body), sha256.Sum256([]byte(body)), body)
}

type object = map[string]any

func shell(result string) object {
	return object{"artifact": object{"parts": []object{{
		"data":     object{"name": "Bash", "response": object{"result": result}},
		"metadata": object{"kagent.dev/a2a/part-type": "function_response"},
	}}}}
}

// failedShell is shell for a call that kagent marked as failed.
func failedShell(result string) object {
	item := shell(result)
	item["artifact"].(object)["parts"].([]object)[0]["data"].(object)["response"].(object)["isError"] = true
	return item
}

func said(text string) object { return object{"artifact": object{"parts": []object{{"text": text}}}} }

// answers are the pages of one finished task, one for each group of items.
func answers(groups ...[]object) map[int]object {
	pages, total, from := map[int]object{}, 0, 0
	for _, g := range groups {
		total += len(g)
	}
	for _, items := range groups {
		for i := range items {
			items[i]["index"] = from + i
		}
		p := object{"session_id": "session-1", "task_id": "task-1", "state": "TASK_STATE_COMPLETED",
			"total_items": total, "from_item": from, "items": items}
		pages[from] = p
		if from += len(items); from < total {
			p["next_item"], p["truncated"] = from, true
		}
	}
	return pages
}

func printed(body string) map[int]object { return answers([]object{shell(frame(base, body))}) }

type fake struct {
	env      map[string]string
	requests atomic.Int32
	mu       sync.Mutex
	calls    []object // the arguments of each get_task
}

func caFile(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600))
	return ca
}

// otherCA is a certificate that signed none of the gateway's.
func otherCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "another CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	ca := filepath.Join(t.TempDir(), "other.pem")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return ca
}

// serve starts a TLS gateway that answers every request with handler.
func serve(t *testing.T, handler http.HandlerFunc) *fake {
	t.Helper()
	g := &fake{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.requests.Add(1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	g.env = map[string]string{"DRYDOCK_GATEWAY_URL": srv.URL, "DRYDOCK_GATEWAY_CA": caFile(t, srv)}
	return g
}

// toolGateway serves get_task over MCP as drydock's filter does: stateless, one JSON reply to each POST.
func toolGateway(t *testing.T, get func(from int) *mcp.CallToolResult) *fake {
	t.Helper()
	var g *fake
	server := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "get_task", InputSchema: object{"type": "object"}},
		func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args object
			if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
				return nil, err
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			g.calls = append(g.calls, args)
			from, _ := args["from_item"].(float64)
			return get(int(from)), nil
		})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	g = serve(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/mcp", r.URL.RequestURI())
		if r.Header.Get("Authorization") != "Bearer "+bearer {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})
	return g
}

func pagesGateway(t *testing.T, pages map[int]object) *fake {
	t.Helper()
	return toolGateway(t, func(from int) *mcp.CallToolResult {
		return &mcp.CallToolResult{StructuredContent: pages[from]}
	})
}

type result struct {
	status         int
	stdout, stderr string
}

func invoke(t *testing.T, env map[string]string, stdin io.Reader, args ...string) result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	status := run(t.Context(), args, func(name string) string { return env[name] }, stdin, &stdout, &stderr)
	for _, out := range []string{stdout.String(), stderr.String()} {
		assert.NotContains(t, out, bearer)
		assert.NotContains(t, out, canary)
	}
	return result{status, stdout.String(), stderr.String()}
}

func flags(out string, more ...string) []string {
	return append([]string{"--session", "session-1", "--task", "task-1", "--commit", base, "--out", out}, more...)
}

func fetchFrom(t *testing.T, g *fake, out string, more ...string) result {
	t.Helper()
	return invoke(t, g.env, strings.NewReader(header), flags(out, more...)...)
}

func refused(t *testing.T, r result, out, line string) {
	t.Helper()
	assert.Equal(t, 1, r.status)
	assert.Equal(t, "drydock-patch-fetch: "+line+"\n", r.stderr)
	assert.Empty(t, r.stdout)
	if out != "" {
		assert.NoFileExists(t, out)
	}
}

func TestFetch_WritesThePatch(t *testing.T) {
	t.Parallel()
	body := section("main.go", canary) + section("Makefile", "all:") + section(`x\033[2J\342\200\256y`, "z")
	g := pagesGateway(t, answers(
		[]object{said("I will print the patch"), said(frame(base, section("elsewhere", "x")))},
		[]object{shell("ran the tests\n" + frame(base, body))},
	))
	out := filepath.Join(t.TempDir(), "change.patch")
	r := fetchFrom(t, g, out)
	require.Equal(t, 0, r.status, r.stderr)
	require.Empty(t, r.stderr)

	got, err := os.ReadFile(out) //nolint:gosec // written by the command under test
	require.NoError(t, err)
	assert.Equal(t, body, string(got))
	info, err := os.Stat(out)
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o600), info.Mode())

	assert.Equal(t, "wrote '"+out+"' ("+strconv.Itoa(len(body))+" bytes); nothing was applied\n"+
		"\nchanged paths to read first, as they are binary or can run code or steer a tool (a help for you, not a safety check):\n"+
		"  Makefile\n"+
		"\nother changed paths:\n"+
		"  main.go\n"+
		"  \"x\\x1b[2J\\u202ey\"\n"+
		applying(base, body, out), r.stdout)

	g.mu.Lock()
	defer g.mu.Unlock()
	call := func(from float64) object {
		return object{"session_id": "session-1", "task_id": "task-1", "from_item": from, "max_bytes": float64(1 << 20)}
	}
	assert.Equal(t, []object{call(0), call(2)}, g.calls)
}

// applying is the part of the report that says how to apply the patch body against commit, written to out.
func applying(commit, body, out string) string {
	tree := "../patch-" + commit[:12] + "-" + fmt.Sprintf("%x", sha256.Sum256([]byte(body)))[:12]
	return "\nto apply it, paste this at the top of your clone of the repository. Its last command shows the whole change: " +
		"read that, not the patch file, before you run anything from it:\n" +
		"  git worktree add --detach " + tree + " " + commit + " &&\n" +
		"    cd " + tree + " &&\n" +
		"    git apply --check '" + out + "' &&\n" +
		"    git apply --index '" + out + "' &&\n" +
		"    git diff --cached --text --color=never --no-ext-diff --no-textconv | less -+r -+R\n"
}

func TestFetch_NothingSensitive(t *testing.T) {
	t.Parallel()
	r := fetchFrom(t, pagesGateway(t, printed(section("main.go", "x"))), filepath.Join(t.TempDir(), "p"))
	require.Equal(t, 0, r.status, r.stderr)
	assert.Contains(t, r.stdout, "not a safety check):\n  none\n\nother changed paths:\n  main.go\n")
}

func TestFetch_Refused(t *testing.T) {
	t.Parallel()
	working := printed(section("a", canary))
	working[0]["state"] = "TASK_STATE_WORKING"
	symlink := strings.Replace(section("a", canary), "100644", "120000", 1)
	toolError := func(code string) func(int) *mcp.CallToolResult {
		return func(int) *mcp.CallToolResult {
			failed := &mcp.CallToolResult{}
			failed.SetError(errors.New("words the server chose: " + canary))
			failed.Meta = mcp.Meta{"kagent.dev/error-code": code}
			return failed
		}
	}
	page := func(pages map[int]object) func(int) *mcp.CallToolResult {
		return func(from int) *mcp.CallToolResult { return &mcp.CallToolResult{StructuredContent: pages[from]} }
	}
	for _, tc := range []struct {
		name, line string
		get        func(int) *mcp.CallToolResult
	}{
		{"no block", "no patch block in a shell result that succeeded",
			page(answers([]object{said(frame(base, section("a", canary)))}))},
		{"only a call that failed", "no patch block in a shell result that succeeded",
			page(answers([]object{failedShell(frame(base, section("a", canary)))}))},
		{"another base", "base is " + strings.Repeat("a", 40) + ", not the commit you gave",
			page(answers([]object{shell(frame(strings.Repeat("a", 40), section("a", canary)))}))},
		{"still working", "the task has not finished", page(working)},
		{"an item left out", "the task holds an item too large to read",
			page(answers([]object{shell(frame(base, section("a", canary))), {"omitted_bytes": 2 << 20}}))},
		{"an item left out on a later page", "the task holds an item too large to read",
			page(answers([]object{shell(frame(base, section("a", canary)))}, []object{{"omitted_bytes": 2 << 20}}))},
		{"a symbolic link", "the patch adds or changes a symbolic link or a submodule", page(printed(symlink))},
		{"not git's output", "the patch holds a line that is not git diff output",
			page(printed(section("a", canary) + canary + "\n"))},
		{"a path into .git", "the patch names a path that leaves the work tree or enters .git",
			page(printed(section(".git/config", canary)))},
		{"a clipped block", "the patch is 40 bytes, not the 400 its header says",
			page(answers([]object{shell(fmt.Sprintf("-----BEGIN DRYDOCK PATCH-----\nbase %s\nbytes 400\nsha256 %s\n\n%s",
				base, strings.Repeat("0", 64), strings.Repeat("y", 40)))}))},
		{"not found", "the gateway found no such session and task", toolError("not_found")},
		{"another tool error", "get_task failed", toolError("internal")},
		{"no structured content", "get_task gave an answer this command cannot read",
			func(int) *mcp.CallToolResult {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: canary}}}
			}},
		{"an answer over the bound", "the gateway's answer is over 8 MiB", func(int) *mcp.CallToolResult {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("x", 9<<20)}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := filepath.Join(t.TempDir(), "p")
			refused(t, fetchFrom(t, toolGateway(t, tc.get), out), out, tc.line)
		})
	}
}

func TestFetch_MaxKiB(t *testing.T) {
	t.Parallel()
	over := section("a", strings.Repeat("x", 24<<10))
	for _, tc := range []struct {
		name    string
		flags   []string
		written bool
	}{
		{"the default is 24", nil, false},
		{"raised", []string{"--max-kib", "25"}, true},
		{"the most", []string{"--max-kib", "512"}, true},
		{"the least", []string{"--max-kib", "1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := filepath.Join(t.TempDir(), "p")
			r := fetchFrom(t, pagesGateway(t, printed(over)), out, tc.flags...)
			if !tc.written {
				refused(t, r, out, "the patch is over --max-kib")
				return
			}
			require.Equal(t, 0, r.status, r.stderr)
			assert.FileExists(t, out)
		})
	}
}

func TestFetch_GatewayFailures(t *testing.T) {
	t.Parallel()
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, canary)
		}
	}
	const unreached = "could not read from the gateway"
	var followed atomic.Int32
	elsewhere := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	t.Cleanup(elsewhere.Close)
	for _, tc := range []struct {
		name, line string
		handler    http.HandlerFunc
	}{
		{"401", "the gateway refused the bearer (HTTP 401)", status(http.StatusUnauthorized)},
		{"403", "the gateway refused the bearer (HTTP 403)", status(http.StatusForbidden)},
		{"429", "the gateway has no free call (HTTP 429); run the command again", status(http.StatusTooManyRequests)},
		{"503", "the gateway answered HTTP 503", status(http.StatusServiceUnavailable)},
		{"a redirect", "the gateway answered HTTP 307", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL+"/mcp", http.StatusTemporaryRedirect)
		}},
		{"not MCP", unreached, status(http.StatusOK)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := filepath.Join(t.TempDir(), "p")
			refused(t, fetchFrom(t, serve(t, tc.handler), out), out, tc.line)
		})
	}
	t.Run("another CA", func(t *testing.T) {
		t.Parallel()
		g := pagesGateway(t, printed(section("a", "x")))
		g.env["DRYDOCK_GATEWAY_CA"] = otherCA(t)
		out := filepath.Join(t.TempDir(), "p")
		refused(t, fetchFrom(t, g, out), out, unreached)
		assert.Zero(t, g.requests.Load())
	})
	t.Run("a redirect to the endpoint itself", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		seen := map[string]int{} // by body: the client may ask more than one thing, but each only once
		g := serve(t, func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			mu.Lock()
			defer mu.Unlock()
			seen[string(body)]++
			if seen[string(body)] == 1 { // a followed redirect ends here, so a broken client cannot loop
				http.Redirect(w, r, "/mcp", http.StatusTemporaryRedirect)
			}
		})
		out := filepath.Join(t.TempDir(), "p")
		refused(t, fetchFrom(t, g, out), out, "the gateway answered HTTP 307")
		mu.Lock()
		defer mu.Unlock()
		require.NotEmpty(t, seen)
		for body, n := range seen {
			assert.Equal(t, 1, n, "no redirect is followed: %s", body)
		}
	})
	t.Run("nothing listening", func(t *testing.T) {
		t.Parallel()
		g := pagesGateway(t, printed(section("a", "x")))
		g.env["DRYDOCK_GATEWAY_URL"] = "https://127.0.0.1:1"
		out := filepath.Join(t.TempDir(), "p")
		refused(t, fetchFrom(t, g, out), out, unreached)
	})
	t.Cleanup(func() { assert.Zero(t, followed.Load(), "a redirect was followed") })
}

type sent func(*http.Request) (*http.Response, error)

func (s sent) RoundTrip(r *http.Request) (*http.Response, error) { return s(r) }

// The bearer goes to the gateway's endpoint and nowhere else, whatever the MCP client asks for.
func TestBoundary_OnlyTheEndpoint(t *testing.T) {
	t.Parallel()
	var seen []string
	edge := &boundary{gateway: &gateway{
		endpoint: "https://gateway.invalid/mcp", authorization: "Bearer " + bearer,
		transport: sent(func(r *http.Request) (*http.Response, error) {
			seen = append(seen, r.URL.String()+" "+r.Header.Get("Authorization"))
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
	}}
	for _, tc := range []struct {
		name, url string
		sent      bool
	}{
		{"the endpoint", "https://gateway.invalid/mcp", true},
		{"another path", "https://gateway.invalid/other", false},
		{"a query", "https://gateway.invalid/mcp?x=1", false},
		{"another host", "https://other.invalid/mcp", false},
		{"plain HTTP", "http://gateway.invalid/mcp", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen = nil
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.url, strings.NewReader("{}"))
			resp, err := edge.RoundTrip(req)
			assert.Empty(t, req.Header.Get("Authorization"), "the request given is not changed")
			if !tc.sent {
				require.Error(t, err)
				assert.Empty(t, seen)
				return
			}
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			assert.Equal(t, []string{tc.url + " Bearer " + bearer}, seen)
		})
	}
}

func TestFetch_Interrupted(t *testing.T) {
	t.Parallel()
	g := pagesGateway(t, printed(section("a", "x")))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out := filepath.Join(t.TempDir(), "p")
	var stdout, stderr bytes.Buffer
	code := run(ctx, flags(out), func(name string) string { return g.env[name] }, strings.NewReader(header), &stdout, &stderr)
	refused(t, result{code, stdout.String(), stderr.String()}, out, "interrupted")
}

func TestFetch_OutFile(t *testing.T) {
	t.Parallel()
	g := pagesGateway(t, printed(section("a", canary)))
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing")
	require.NoError(t, os.WriteFile(existing, []byte("mine\n"), 0o600))
	dangling := filepath.Join(dir, "dangling")
	require.NoError(t, os.Symlink(filepath.Join(dir, "target"), dangling))

	refused(t, fetchFrom(t, g, existing), "", existing+" already exists")
	kept, err := os.ReadFile(existing) //nolint:gosec // written by this test
	require.NoError(t, err)
	assert.Equal(t, "mine\n", string(kept))
	refused(t, fetchFrom(t, g, dangling), filepath.Join(dir, "target"), dangling+" already exists")
	refused(t, fetchFrom(t, g, dir), "", dir+" already exists")
	missing := filepath.Join(dir, "no", "such")
	refused(t, fetchFrom(t, g, missing), missing, "could not write "+missing+": no such file or directory")
	// The temporary file can be made there and the link cannot, as on a file system without hard links.
	long := filepath.Join(dir, strings.Repeat("n", 300))
	refused(t, fetchFrom(t, g, long), "", "could not write "+long+": file name too long")
	assert.Equal(t, []string{"dangling", "existing"}, listed(t, dir), "a refusal left a file behind")

	// A path that is taken is named as that in a directory that takes no new file, too.
	locked := filepath.Join(t.TempDir(), "locked")
	require.NoError(t, os.Mkdir(locked, 0o700))
	taken := filepath.Join(locked, "p")
	require.NoError(t, os.WriteFile(taken, []byte("mine\n"), 0o600))
	require.NoError(t, os.Chmod(locked, 0o500))                      //nolint:gosec // a directory of this test
	t.Cleanup(func() { assert.NoError(t, os.Chmod(locked, 0o700)) }) //nolint:gosec // so that it can be removed
	refused(t, fetchFrom(t, g, taken), "", taken+" already exists")
}

func listed(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// halfway is content that runs between once half of it is written.
type halfway struct {
	content []byte
	between func() error
}

func (h halfway) WriteTo(w io.Writer) (int64, error) {
	half, err := w.Write(h.content[:len(h.content)/2])
	if err == nil {
		err = h.between()
	}
	if err != nil {
		return int64(half), err
	}
	rest, err := w.Write(h.content[half:])
	return int64(half + rest), err
}

// The file appears whole, so a command killed part of the way leaves nothing at the path, and it never
// replaces what was put there in the meantime.
func TestWriteNew(t *testing.T) {
	t.Parallel()
	full := errors.New("no space left")
	for _, tc := range []struct {
		name  string
		then  func(path string) error // once half is written
		want  error
		left  []string // the names in the directory afterwards
		holds string   // what the path then gives, where it gives anything
	}{
		{"nothing in the way", func(string) error { return nil }, nil, []string{"p"}, "content"},
		{"the write fails", func(string) error { return full }, full, nil, ""},
		{"a file appears at the path",
			func(path string) error { return os.WriteFile(path, []byte("mine"), 0o600) }, fs.ErrExist, []string{"p"}, "mine"},
		{"a link appears at the path",
			func(path string) error { return os.Symlink("target", path) }, fs.ErrExist, []string{"p"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "p")
			err := writeNew(path, halfway{[]byte("content"), func() error {
				assert.NoFileExists(t, path, "a part of the file is at the path")
				return tc.then(path)
			}})
			require.ErrorIs(t, err, tc.want)
			assert.Equal(t, tc.left, listed(t, dir))
			if tc.holds == "" {
				return
			}
			got, err := os.ReadFile(path) //nolint:gosec // in a test directory
			require.NoError(t, err)
			assert.Equal(t, tc.holds, string(got))
			info, err := os.Lstat(path)
			require.NoError(t, err)
			assert.Equal(t, fs.FileMode(0o600), info.Mode())
		})
	}
}

// cut is a writer whose disk fills up part of the way, or whose close fails.
type cut struct {
	*os.File
	write, shut error
}

func (c cut) Write(p []byte) (int, error) {
	n, err := c.File.Write(p[:len(p)/2])
	if c.write == nil {
		var rest int
		rest, err = c.File.Write(p[n:])
		n += rest
	}
	return n, errors.Join(err, c.write)
}

func (c cut) Close() error { return errors.Join(c.File.Close(), c.shut) }

func TestFill_LeavesNothing(t *testing.T) {
	t.Parallel()
	full := errors.New("no space left")
	for _, tc := range []struct {
		name        string
		write, shut error
	}{
		{"a write fails", full, nil},
		{"the close fails", nil, full},
		{"both succeed", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "p")
			f, err := os.Create(path) //nolint:gosec // in a test directory
			require.NoError(t, err)
			err = fill(cut{f, tc.write, tc.shut}, path, bytes.NewReader([]byte("content")))
			if tc.write == nil && tc.shut == nil {
				require.NoError(t, err)
				assert.FileExists(t, path)
				return
			}
			require.ErrorIs(t, err, full)
			assert.NoFileExists(t, path)
		})
	}
}

type unread struct{ t *testing.T }

func (u unread) Read([]byte) (int, error) {
	u.t.Error("standard input was read")
	return 0, io.EOF
}

func TestUsage(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "p")
	g := pagesGateway(t, printed(section("a", "x")))
	with := func(flag, value string) []string {
		args := flags(out, "--max-kib", "24")
		for i := 0; i < len(args); i += 2 {
			if args[i] == flag {
				args[i+1] = value
			}
		}
		return args
	}
	without := func(flag string) []string {
		args := flags(out)
		for i := 0; i < len(args); i += 2 {
			if args[i] == flag {
				return append(args[:i:i], args[i+2:]...)
			}
		}
		return args
	}
	const (
		ids    = "give a session and a task ID of 1 to 128 letters, digits and ._~-"
		commit = "give a commit ID of 40 lowercase hexadecimal digits"
		kib    = "give a whole number from 1 to 512"
		file   = "give a file name with nothing unprintable in its full path"
		needed = "--session, --task, --commit and --out are all needed"
	)
	for _, tc := range []struct {
		name, says string
		args       []string
	}{
		{"no session", needed, without("--session")},
		{"no task", needed, without("--task")},
		{"no commit", needed, without("--commit")},
		{"no out", needed, without("--out")},
		{"an empty session", ids, with("--session", "")},
		{"a session with a slash", ids, with("--session", "a/b")},
		{"a session of 129", ids, with("--session", strings.Repeat("a", 129))},
		{"a task with a space", ids, with("--task", "a b")},
		{"a task with a newline", ids, with("--task", "a\n")},
		{"a short commit", commit, with("--commit", base[:39])},
		{"a long commit", commit, with("--commit", base+"a")},
		{"an uppercase commit", commit, with("--commit", strings.ToUpper(base))},
		{"a commit that is a name", commit, with("--commit", "HEAD")},
		{"an empty out", file, with("--out", "")},
		{"an out with an escape", file, with("--out", "a\x1bb")},
		{"an out with a newline", file, with("--out", "a\nb")},
		{"no kib", kib, with("--max-kib", "0")},
		{"too many kib", kib, with("--max-kib", "513")},
		{"a negative kib", kib, with("--max-kib", "-1")},
		{"not a number", kib, with("--max-kib", "24k")},
		{"an argument", "it takes flags only", append(flags(out), "extra")},
		{"an unknown flag", "flag provided but not defined: -apply", append(flags(out), "--apply")},
		{"an unknown flag with a terminal escape", `"flag provided but not defined: -\x1b[2Jx"`,
			append(flags(out), "--\x1b[2Jx")},
		{"help", "", []string{"-h"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := invoke(t, g.env, unread{t}, tc.args...)
			assert.Equal(t, 2, r.status)
			assert.Empty(t, r.stdout)
			assert.True(t, strings.HasSuffix(r.stderr, usage), r.stderr)
			if tc.says == "" {
				assert.Equal(t, usage, r.stderr)
				return
			}
			assert.Contains(t, r.stderr, tc.says)
		})
	}
	t.Cleanup(func() {
		assert.Zero(t, g.requests.Load())
		assert.NoFileExists(t, out)
	})
}

func TestSettings(t *testing.T) {
	t.Parallel()
	g := pagesGateway(t, printed(section("a", "x")))
	notPEM := filepath.Join(t.TempDir(), "ca")
	require.NoError(t, os.WriteFile(notPEM, []byte("text\n"), 0o600))
	const (
		url  = "DRYDOCK_GATEWAY_URL must be set to the gateway's bare HTTPS origin"
		path = "DRYDOCK_GATEWAY_CA must be set to the absolute path of the gateway's CA, a PEM file"
		none = `no bearer on standard input; pipe the header helper, which prints {"Authorization":"Bearer ..."}, into this command`
	)
	for _, tc := range []struct {
		name, env, value, stdin, says string
	}{
		{"no URL", "DRYDOCK_GATEWAY_URL", "", header, url},
		{"a plain URL", "DRYDOCK_GATEWAY_URL", "http://localhost:18443", header, url},
		{"a URL with a path", "DRYDOCK_GATEWAY_URL", "https://localhost:18443/mcp", header, url},
		{"no CA", "DRYDOCK_GATEWAY_CA", "", header, path},
		{"a relative CA", "DRYDOCK_GATEWAY_CA", "ca.pem", header, path},
		{"a CA that is not there", "DRYDOCK_GATEWAY_CA", notPEM + ".none", header, "DRYDOCK_GATEWAY_CA is not a readable file"},
		{"a CA with no certificate", "DRYDOCK_GATEWAY_CA", notPEM, header, "DRYDOCK_GATEWAY_CA holds no PEM certificate"},
		{"no standard input", "", "", "", none},
		{"a bare token", "", "", bearer, none},
		{"another scheme", "", "", `{"Authorization":"Basic ` + bearer + `"}`, none},
		{"a header injected", "", "", `{"Authorization":"Bearer ` + bearer + `\r\nX: y"}`, none},
		{"too much input", "", "", header + strings.Repeat(" ", 16<<10), none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := map[string]string{}
			for k, v := range g.env {
				env[k] = v
			}
			if tc.env != "" {
				env[tc.env] = tc.value
			}
			out := filepath.Join(t.TempDir(), "p")
			r := invoke(t, env, strings.NewReader(tc.stdin), flags(out)...)
			assert.Equal(t, 2, r.status)
			assert.Equal(t, "drydock-patch-fetch: "+tc.says+"\n", r.stderr)
			assert.Empty(t, r.stdout)
			assert.NoFileExists(t, out)
		})
	}
	t.Cleanup(func() { assert.Zero(t, g.requests.Load()) })
}

// gitEnv runs git, and a shell that starts it, with none of the caller's settings.
func gitEnv(home string) []string {
	return []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid"}
}

func sh(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-euc", script) //nolint:gosec // a script of this test
	cmd.Dir, cmd.Env = dir, gitEnv(dir)
	out, err := cmd.Output()
	require.NoError(t, err, script)
	return string(out)
}

func TestShellQuote(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"a", "a b", "it's", "''", `'\''`, "$(exit 1)`exit 1`", `a\b"c`, "-x", "~", "a;exit 1|b&c>d*"} {
		t.Run(s, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, s, sh(t, t.TempDir(), "printf %s "+shellQuote(s)))
		})
	}
}

// repository is a new clone holding one commit, made with message, and that commit.
func repository(t *testing.T, message string) (clone, commit string) {
	t.Helper()
	clone = filepath.Join(t.TempDir(), "clone")
	require.NoError(t, os.Mkdir(clone, 0o700))
	commit = strings.TrimSpace(sh(t, clone, `git init -q . && printf 'a\n' > main.go && git add -A &&
git commit -qm `+message+` --no-gpg-sign && git rev-parse HEAD`))
	return clone, commit
}

// made is the patch of what change does in clone, as git writes it in the sandbox. The clone is left as it was.
func made(t *testing.T, clone, change string) string {
	t.Helper()
	return sh(t, clone, change+"\ngit add -A\ngit diff --cached --binary --full-index\ngit reset -q --hard")
}

// commands are the lines of the report that apply the patch.
func commands(t *testing.T, report string) string {
	t.Helper()
	_, rest, found := strings.Cut(report, "\n  git worktree add ")
	require.True(t, found, report)
	require.NotContains(t, rest, "\n\n", "the commands end the report")
	return "  git worktree add " + rest
}

// treeOf is the directory the commands make, as they name it.
func treeOf(t *testing.T, chain string) string {
	t.Helper()
	fields := strings.Fields(chain)
	require.Greater(t, len(fields), 4, chain)
	return fields[4]
}

// paste runs the printed commands as a paste into bash does, without -e, and returns the status and output.
func paste(t *testing.T, dir, chain string) (int, string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", chain) //nolint:gosec // what the command printed
	cmd.Dir, cmd.Env = dir, gitEnv(dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit, chain)
	}
	return cmd.ProcessState.ExitCode(), string(out)
}

// fetchAgainst fetches body, a patch against commit, and returns the report.
func fetchAgainst(t *testing.T, commit, body string) string {
	t.Helper()
	g := pagesGateway(t, answers([]object{shell(frame(commit, body))}))
	out := filepath.Join(t.TempDir(), "it's a $patch") // a name the printed commands must quote
	r := invoke(t, g.env, strings.NewReader(header), flags(out, "--commit", commit)...)
	require.Equal(t, 0, r.status, r.stderr)
	return r.stdout
}

// The commands it prints, pasted as printed, give the tree the patch was made from. A step that fails stops
// the rest, so nothing is applied to the reader's clone or on top of an earlier patch.
func TestFetch_PrintedCommandsApply(t *testing.T) {
	t.Parallel()
	// fetched is a clone, its commit and the commands for a patch against it.
	fetched := func(t *testing.T) (clone, commit, chain string) {
		t.Helper()
		clone, commit = repository(t, "base")
		body := made(t, clone, `printf 'b\n' >> main.go && printf '#!/bin/sh\n' > run.sh`)
		return clone, commit, commands(t, fetchAgainst(t, commit, body))
	}
	t.Run("applies", func(t *testing.T) {
		t.Parallel()
		clone, _, chain := fetched(t)
		status, out := paste(t, clone, chain)
		require.Equal(t, 0, status, out)
		tree := filepath.Join(clone, treeOf(t, chain))
		assert.Equal(t, "a\nb\n", sh(t, tree, "cat main.go"))
		assert.Equal(t, "#!/bin/sh\n", sh(t, tree, "cat run.sh"))
		assert.Contains(t, out, "\n+b\n")
		assert.Empty(t, sh(t, clone, "git status --porcelain"), "the tree the person works in is untouched")
	})
	t.Run("the commit is not in the clone", func(t *testing.T) {
		t.Parallel()
		_, _, chain := fetched(t)
		other, _ := repository(t, "another") // the patch would apply to its files
		status, out := paste(t, other, chain)
		assert.NotEqual(t, 0, status, out)
		assert.Empty(t, sh(t, other, "git status --porcelain"))
	})
	t.Run("the directory is already there", func(t *testing.T) {
		t.Parallel()
		clone, commit, chain := fetched(t)
		tree := treeOf(t, chain)
		sh(t, clone, "git worktree add -q --detach "+tree+" "+commit)
		status, out := paste(t, clone, chain)
		assert.NotEqual(t, 0, status, out)
		assert.Empty(t, sh(t, filepath.Join(clone, tree), "git status --porcelain"))
		assert.Empty(t, sh(t, clone, "git status --porcelain"))
	})
}

// The last command shows the whole change: a new file, and one the patch's own .gitattributes would hide.
func TestFetch_PrintedCommandsShowTheWholeChange(t *testing.T) {
	t.Parallel()
	clone, commit := repository(t, "base")
	// The attributes come last, or git would not write the diff of main.go as text.
	body := sh(t, clone, `printf 'added line\n' >> main.go && printf 'new file\n' > new.txt && git add -A
git diff --cached --binary --full-index
printf '*.go -diff\n' > .gitattributes && git add .gitattributes
git diff --cached --binary --full-index -- .gitattributes
git reset -q --hard`)
	chain := commands(t, fetchAgainst(t, commit, body))
	status, out := paste(t, clone, chain)
	require.Equal(t, 0, status, out)
	assert.Contains(t, out, "\n+added line\n")
	assert.Contains(t, out, "\n+new file\n")
	assert.Contains(t, sh(t, filepath.Join(clone, treeOf(t, chain)), "git diff --cached"), "Binary files",
		"a plain diff is hidden by the attributes")
}

// A patch with a binary file, a path to read first and a plain one, from a run that failed.
func TestFetch_Report(t *testing.T) {
	t.Parallel()
	clone, commit := repository(t, "base")
	body := made(t, clone, `printf 'b \033[8mc\n' >> main.go && printf 'all:\n' > Makefile && printf '\000\001\002' > logo.png`)
	escape := strings.Count(body[:strings.IndexByte(body, '\x1b')], "\n") + 1
	pages := answers([]object{shell(frame(commit, body))})
	pages[0]["state"] = "TASK_STATE_FAILED"
	out := filepath.Join(t.TempDir(), "change.patch")
	g := pagesGateway(t, pages)
	r := invoke(t, g.env, strings.NewReader(header), flags(out, "--commit", commit)...)
	require.Equal(t, 0, r.status, r.stderr)

	assert.Equal(t, "wrote '"+out+"' ("+strconv.Itoa(len(body))+" bytes); nothing was applied\n"+
		"\nchanged paths to read first, as they are binary or can run code or steer a tool (a help for you, not a safety check):\n"+
		"  Makefile\n"+
		"  logo.png (binary)\n"+
		"\nother changed paths:\n"+
		"  main.go\n"+
		"\nthe run ended as failed, so its work may be unfinished\n"+
		"\ngit can leave out a file whose binary data it cannot read, and every file after it, so check that "+
		"git status --short names every binary path\n"+
		"\nthe patch holds characters that can hide or reorder text on a screen, so check each line of the file "+
		"numbered here: "+strconv.Itoa(escape)+"\n"+
		applying(commit, body, out), r.stdout)

	chain := commands(t, r.stdout)
	status, shown := paste(t, clone, chain)
	require.Equal(t, 0, status, shown)
	assert.Equal(t, "\x00\x01\x02", sh(t, filepath.Join(clone, treeOf(t, chain)), "cat logo.png"))
}

// Each line with such a character is named: the first ten by number and the rest by count.
func TestFetch_ControlLines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		lines int // how many of the patch's lines hold one: every seventh, from line 7
		want  string
	}{
		{"none", 0, ""},
		{"one", 1, "7"},
		{"several", 3, "7, 14, 21"},
		{"ten", 10, "7, 14, 21, 28, 35, 42, 49, 56, 63, 70"},
		{"eleven", 11, "7, 14, 21, 28, 35, 42, 49, 56, 63, 70 and 1 more"},
		{"many", 25, "7, 14, 21, 28, 35, 42, 49, 56, 63, 70 and 15 more"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var body strings.Builder
			body.WriteString(section("plain", "x"))
			if tc.lines > 0 {
				body.Reset()
			}
			for i := range tc.lines {
				body.WriteString(section("f"+strconv.Itoa(i), "\x1b[8m"))
			}
			r := fetchFrom(t, pagesGateway(t, printed(body.String())), filepath.Join(t.TempDir(), "p"))
			require.Equal(t, 0, r.status, r.stderr)
			if tc.want == "" {
				assert.NotContains(t, r.stdout, "hide or reorder")
				return
			}
			assert.Contains(t, r.stdout, "\nthe patch holds characters that can hide or reorder text on a screen, so "+
				"check each line of the file numbered here: "+tc.want+"\n")
		})
	}
}

// A run that did not complete is named after the paths, in fixed words.
func TestFetch_HowTheRunEnded(t *testing.T) {
	t.Parallel()
	for state, words := range map[string]string{
		"TASK_STATE_COMPLETED": "",
		"TASK_STATE_FAILED":    "\nthe run ended as failed, so its work may be unfinished\n",
		"TASK_STATE_CANCELED":  "\nthe run ended as canceled, so its work may be unfinished\n",
		"TASK_STATE_REJECTED":  "\nthe run ended as rejected, so its work may be unfinished\n",
	} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			pages := printed(section("a", "x"))
			pages[0]["state"] = state
			r := fetchFrom(t, pagesGateway(t, pages), filepath.Join(t.TempDir(), "p"))
			require.Equal(t, 0, r.status, r.stderr)
			if words == "" {
				assert.NotContains(t, r.stdout, "the run ended")
				return
			}
			assert.Contains(t, r.stdout, "other changed paths:\n  a\n"+words)
		})
	}
}

// gatewayOf builds newGateway's client of g.
func gatewayOf(t *testing.T, g *fake) *gateway {
	t.Helper()
	gw, err := newGateway(func(name string) string { return g.env[name] }, strings.NewReader(header))
	require.NoError(t, err)
	return gw
}

// Both are asked of the fields: a request to a loopback address never takes a proxy, and Go's client refuses
// a version below TLS 1.2 even with no minimum set.
func TestGateway_Transport(t *testing.T) {
	t.Parallel()
	transport, ok := gatewayOf(t, pagesGateway(t, nil)).transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, transport.Proxy, "no proxy, from the environment or elsewhere")
	assert.Equal(t, uint16(tls.VersionTLS12), transport.TLSClientConfig.MinVersion)
}

// Every request has a deadline, so a gateway that never answers does not hold the command for ever.
func TestGateway_Timeout(t *testing.T) {
	t.Parallel()
	gw := gatewayOf(t, pagesGateway(t, printed(section("a", "x"))))
	under := gw.transport
	var requests atomic.Int32
	gw.transport = sent(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		deadline, set := r.Context().Deadline()
		assert.True(t, set, "a request with no deadline")
		assert.LessOrEqual(t, time.Until(deadline), requestTimeout)
		return under.RoundTrip(r)
	})
	require.NoError(t, gw.read(t.Context(), "session-1", "task-1", patch.NewRecord("session-1", "task-1")))
	assert.Positive(t, requests.Load())
}

// A gateway that takes a request and never answers it ends the command, at the greeting or at a call.
func TestGateway_NoAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		serve func(*testing.T, http.HandlerFunc) *fake
	}{
		{"the greeting", serve},
		{"a tool call", callGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var held atomic.Int32
			g := tc.serve(t, func(_ http.ResponseWriter, r *http.Request) {
				held.Add(1)
				// The server notices that the client left only once the request has been read.
				_, _ = io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
			})
			gw := gatewayOf(t, g)
			gw.timeout = 750 * time.Millisecond
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			out := filepath.Join(t.TempDir(), "p")
			_, err := fetch(ctx, command{session: "session-1", task: "task-1", commit: base, out: out, file: out,
				maxKiB: defaultMaxKiB}, gw)
			require.EqualError(t, err, "could not read from the gateway")
			require.NoError(t, ctx.Err(), "the command waited until its caller gave up")
			assert.Positive(t, held.Load(), "no request was held")
			assert.NoFileExists(t, out)
		})
	}
}

// callGateway greets as toolGateway does and leaves each tool call to call.
func callGateway(t *testing.T, call http.HandlerFunc) *fake {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1"}, nil)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte(`"method":"tools/call"`)) {
			call(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

// A call whose reply breaks off is not taken up again. The reply says how, and with retries on the client
// would ask for the rest of it.
func TestFetch_NoRetry(t *testing.T) {
	t.Parallel()
	var g *fake
	var atCall atomic.Int32
	g = callGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		atCall.Store(g.requests.Load())
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "id: 1\nretry: 1\ndata: \n\n")
	})
	out := filepath.Join(t.TempDir(), "p")
	refused(t, fetchFrom(t, g, out), out, "could not read from the gateway")
	require.Positive(t, atCall.Load())
	assert.Equal(t, atCall.Load(), g.requests.Load(), "a request followed the failed call")
}

// A reply to a call is read only as the type it names, so a good result under another type is not taken.
func TestFetch_AnswerType(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, as string
		taken    bool
	}{
		{"JSON", "application/json", true},
		{"a web page", "text/html", false},
		{"plain text", "text/plain; charset=utf-8", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := callGateway(t, func(w http.ResponseWriter, r *http.Request) {
				var call struct {
					ID json.RawMessage `json:"id"`
				}
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&call))
				w.Header().Set("Content-Type", tc.as)
				assert.NoError(t, json.NewEncoder(w).Encode(object{"jsonrpc": "2.0", "id": call.ID,
					"result": object{"content": []object{}, "structuredContent": printed(section("a", canary))[0]}}))
			})
			out := filepath.Join(t.TempDir(), "p")
			r := fetchFrom(t, g, out)
			if !tc.taken {
				refused(t, r, out, "could not read from the gateway")
				return
			}
			require.Equal(t, 0, r.status, r.stderr)
			assert.FileExists(t, out)
		})
	}
}

// program is this test binary run as the command itself, with env alone.
func program(ctx context.Context, t *testing.T, env map[string]string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(ctx, os.Args[0], args...) //nolint:gosec // this test binary
	// GOCOVERDIR: without it a binary built for coverage writes a warning on exit.
	cmd.Env = []string{"DRYDOCK_PATCH_FETCH_TEST_RUN_MAIN=1", "GOCOVERDIR=" + t.TempDir()}
	for name, value := range env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	return cmd
}

// A terminal holds no header helper's output, and reading one would wait for ever. This one is a new
// pseudo-terminal that nothing writes to.
func TestProgram_ATerminalIsNotRead(t *testing.T) {
	t.Parallel()
	// The test proves something only where a read of such a terminal waits, as it does on macOS and Linux.
	probe, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	_, err = syscall.Read(probe, make([]byte, 1))
	require.NoError(t, syscall.Close(probe))
	require.ErrorIs(t, err, syscall.EAGAIN, "a read of a new terminal does not wait, so this would prove nothing")
	g := pagesGateway(t, printed(section("a", "x")))
	terminal, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = terminal.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out := filepath.Join(t.TempDir(), "p")
	cmd := program(ctx, t, g.env, flags(out)...)
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = terminal, &stderr
	var exit *exec.ExitError
	require.ErrorAs(t, cmd.Run(), &exit)
	assert.Equal(t, 2, exit.ExitCode(), "the terminal was read until the test gave up")
	assert.Contains(t, stderr.String(), "no bearer on standard input")
	assert.NoFileExists(t, out)
}

// A signal ends the fetch with a message and no file.
func TestProgram_Signals(t *testing.T) {
	t.Parallel()
	for _, signal := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(signal.String(), func(t *testing.T) {
			t.Parallel()
			arrived := make(chan struct{})
			var once sync.Once
			g := callGateway(t, func(_ http.ResponseWriter, r *http.Request) {
				once.Do(func() { close(arrived) })
				<-r.Context().Done()
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			out := filepath.Join(t.TempDir(), "p")
			cmd := program(ctx, t, g.env, flags(out)...)
			var stderr bytes.Buffer
			cmd.Stdin, cmd.Stderr = strings.NewReader(header), &stderr
			require.NoError(t, cmd.Start())
			select {
			case <-arrived:
			case <-ctx.Done():
				t.Fatal("the call never arrived")
			}
			require.NoError(t, cmd.Process.Signal(signal))
			var exit *exec.ExitError
			require.ErrorAs(t, cmd.Wait(), &exit)
			assert.Equal(t, 1, exit.ExitCode())
			assert.Equal(t, "drydock-patch-fetch: interrupted\n", stderr.String())
			assert.NoFileExists(t, out)
		})
	}
}

func TestMain(m *testing.M) {
	if os.Getenv("DRYDOCK_PATCH_FETCH_TEST_RUN_MAIN") == "1" {
		main() // ends the process
	}
	os.Exit(m.Run())
}
