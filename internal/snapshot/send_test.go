package snapshot

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	bearer = "fixture.bearer-value"
	header = `{"Authorization":"Bearer ` + bearer + `"}` + "\n"
	fp     = "0123456789abcdef"
)

func pemFile(t *testing.T, der []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return p
}

func otherCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "another CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return pemFile(t, der)
}

func env(url, ca string) func(string) string {
	return func(name string) string {
		return map[string]string{"DRYDOCK_GATEWAY_URL": url, "DRYDOCK_GATEWAY_CA": ca}[name]
	}
}

// serve starts a TLS gateway and returns a client of it and the count of requests that reached it.
func serve(t *testing.T, handler http.HandlerFunc) (*Gateway, *atomic.Int32) {
	t.Helper()
	var count atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	g, err := NewGateway(env(srv.URL, pemFile(t, srv.Certificate().Raw)), strings.NewReader(header))
	require.NoError(t, err)
	return g, &count
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func stored(commit, url string) string {
	return `{"workspace":{"url":"` + url + `","commit":"` + commit + `"},"files":1,"bytes":1}`
}

func snapshotURL(commit string) string {
	return "https://drydock-snapshots.kagent.svc/" + fp + "/" + commit
}

func TestSend_OnePOSTWithThePack(t *testing.T) {
	t.Parallel()
	s := take(t, folder(t, map[string]string{"a": "content\n", "d/b": "more\n"}))
	received := filepath.Join(t.TempDir(), "pack")
	g, count := serve(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.NoError(t, os.WriteFile(received, body, 0o600))
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/snapshots", r.URL.RequestURI())
		assert.Equal(t, int64(len(body)), r.ContentLength)
		assert.Positive(t, r.ContentLength)
		assert.Equal(t, "application/x-git-packed-objects", r.Header.Get("Content-Type"))
		assert.Equal(t, "Bearer "+bearer, r.Header.Get("Authorization"))
		reply(http.StatusOK, stored(s.Commit, snapshotURL(s.Commit)))(w, r)
	})
	line, err := g.Send(t.Context(), s)
	require.NoError(t, err)
	assert.Equal(t, `workspace {"url":"`+snapshotURL(s.Commit)+`","commit":"`+s.Commit+`"}`, line)
	assert.Equal(t, int32(1), count.Load())

	// What arrived is one self-contained pack of one parentless commit, as the store will check it.
	store := t.TempDir()
	gitIn(t, store, "init", "-q", "--bare")
	pack, err := os.ReadFile(received) //nolint:gosec // written by this test
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(store, "in.pack"), pack, 0o600)) //nolint:gosec // in a test directory
	gitIn(t, store, "index-pack", "--strict", "--fsck-objects", "in.pack")
	require.NoError(t, os.Rename(filepath.Join(store, "in.pack"), filepath.Join(store, "objects", "pack", "in.pack")))
	require.NoError(t, os.Rename(filepath.Join(store, "in.idx"), filepath.Join(store, "objects", "pack", "in.idx")))
	assert.Equal(t, "1\n", gitIn(t, store, "rev-list", "--count", s.Commit))
	assert.Equal(t, "content\n", gitIn(t, store, "cat-file", "blob", s.Commit+":a"))

	transport, ok := g.client.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, transport.Proxy, "no proxy from the environment")
	assert.Equal(t, uint16(tls.VersionTLS12), transport.TLSClientConfig.MinVersion)
	assert.False(t, transport.TLSClientConfig.InsecureSkipVerify)
	assert.Equal(t, 61*time.Minute, g.client.Timeout, "over the longest upload limit of an operator, 60 minutes")
}

func TestSend_Answers(t *testing.T) {
	t.Parallel()
	s := take(t, folder(t, map[string]string{"a": "x"}))
	other := strings.Repeat("f", 40)
	const secretBody = "words-the-server-chose"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"401", 401, secretBody, "status 401: the gateway did not accept the bearer"},
		{"403", 403, secretBody, "status 403: this identity may not upload"},
		{"404", 404, secretBody, "status 404: no snapshot store is there"},
		{"405", 405, "", "status 405: the gateway refused the method"},
		{"411", 411, `{"error":"length_required"}`, "status 411: the gateway got no Content-Length"},
		{"413", 413, `{"error":"too_large","limit_mib":250,"estimate_mib":300}`, "(limit 250 MiB, this snapshot about 300 MiB)"},
		{"413 without numbers", 413, secretBody, "status 413: the snapshot is too large"},
		{"422", 422, `{"error":"invalid_snapshot","reason":"bad_mode"}`, "status 422: the store refused the pack (bad_mode)"},
		{
			"422 for an unused object", 422, `{"reason":"unreferenced_object"}`,
			"an object that its commit does not use (unreferenced_object); running it again will not help",
		},
		{
			"422 for an object that is too large", 422, `{"reason":"object_too_large"}`,
			"larger than the store can hold (object_too_large); raising the operator's limit does not help",
		},
		{
			"422 for a delta", 422, `{"reason":"has_delta"}`,
			"never make, so it was not packed with them; report this to the operator with this reason",
		},
		{"422 with an unknown reason", 422, `{"reason":"` + secretBody + `"}`, "(no known reason)"},
		{"400", 400, `{"error":"bad_request"}`, "status 400: the upload stopped on the way; check the connection"},
		{"502", 502, `{"error":"store_unavailable"}`, "status 502: the store did not answer"},
		{"502 names the time limit too", 502, `{"error":"store_unavailable"}`, "took longer than orchestration.snapshotUploadMinutes"},
		{"503", 503, `{"error":"store_busy"}`, "status 503: the store is busy"},
		{"507", 507, `{"error":"store_full"}`, "status 507: the store is full"},
		{"unknown", 418, secretBody, "status 418: an unexpected answer"},
		{"unknown and huge", 500, strings.Repeat("x", maxAnswer+10), "status 500"},
		{"200 that is not JSON", 200, secretBody, "cannot be read"},
		{"200 that is too long", 200, stored(s.Commit, snapshotURL(s.Commit)) + strings.Repeat(" ", maxAnswer), "cannot be read"},
		{"another commit", 200, stored(other, snapshotURL(other)), "not this snapshot"},
		{"another commit in the URL", 200, stored(s.Commit, snapshotURL(other)), "not this snapshot"},
		{"another commit beside the URL", 200, stored(other, snapshotURL(s.Commit)), "not this snapshot"},
		{"another host", 200, stored(s.Commit, "https://kagent-controller.kagent.svc/"+fp+"/"+s.Commit), "not this snapshot"},
		{"a port", 200, stored(s.Commit, "https://drydock-snapshots.kagent.svc:8443/"+fp+"/"+s.Commit), "not this snapshot"},
		{"a suffix", 200, stored(s.Commit, snapshotURL(s.Commit)+"/x"), "not this snapshot"},
		{"a short fingerprint", 200, stored(s.Commit, "https://drydock-snapshots.kagent.svc/abc/"+s.Commit), "not this snapshot"},
		{"nothing", 200, "{}", "not this snapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, count := serve(t, reply(tc.status, tc.body))
			line, err := g.Send(t.Context(), s)
			require.ErrorContains(t, err, tc.want)
			assert.Empty(t, line)
			var refusal *Refusal
			assert.NotErrorAs(t, err, &refusal, "something left, so this is not a refusal")
			assert.NotContains(t, err.Error(), secretBody)
			assert.NotContains(t, err.Error(), bearer)
			assert.NotContains(t, err.Error(), other)
			assert.Equal(t, int32(1), count.Load(), "one POST, never a retry")
		})
	}
}

// pack-objects runs after Take, under the same deadline.
func TestSend_PackingDeadline(t *testing.T) {
	s := take(t, folder(t, map[string]string{"a": "x"}))
	g, count := serve(t, reply(http.StatusOK, stored(s.Commit, snapshotURL(s.Commit))))
	was := takeTimeout
	t.Cleanup(func() { takeTimeout = was })
	takeTimeout = time.Nanosecond
	_, err := g.Send(t.Context(), s)
	var refusal *Refusal
	require.ErrorAs(t, err, &refusal)
	require.ErrorContains(t, err, "packing the folder took longer than 1ns")
	assert.Zero(t, count.Load())
}

func redirect(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Redirect(w, r, "/elsewhere", status)
	}
}

func TestSend_Failures(t *testing.T) {
	s := take(t, folder(t, map[string]string{"a": "x"}))
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		timeout time.Duration
		want    string
	}{
		{name: "a 302 is not followed", handler: redirect(http.StatusFound), want: "status 302"},
		{name: "a 303 is not followed", handler: redirect(http.StatusSeeOther), want: "status 303"},
		{name: "a 307 is not followed", handler: redirect(http.StatusTemporaryRedirect), want: "status 307"},
		{name: "a dropped connection", handler: func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		}, want: "the connection to the gateway failed"},
		{name: "a gateway that never answers", timeout: 200 * time.Millisecond, handler: func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}, want: "the upload timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, count := serve(t, tc.handler)
			if tc.timeout > 0 {
				g.client.Timeout = tc.timeout
			}
			_, err := g.Send(t.Context(), s)
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), bearer)
			assert.Equal(t, int32(1), count.Load())
		})
	}
}

func TestSend_TLS(t *testing.T) {
	t.Parallel()
	s := take(t, folder(t, map[string]string{"a": "x"}))
	for _, tc := range []struct {
		name  string
		limit uint16
		ca    func(*testing.T, *httptest.Server) string
		want  string
	}{
		{"a CA that did not sign the server", tls.VersionTLS13, func(t *testing.T, _ *httptest.Server) string {
			t.Helper()
			return otherCA(t)
		}, "the gateway's certificate did not verify"},
		{"a server of TLS 1.1", tls.VersionTLS11, func(t *testing.T, srv *httptest.Server) string {
			t.Helper()
			return pemFile(t, srv.Certificate().Raw)
		}, "the connection to the gateway failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { count.Add(1) }))
			srv.TLS = &tls.Config{MinVersion: tls.VersionTLS10, MaxVersion: tc.limit} //nolint:gosec // a server the client must refuse
			srv.Config.ErrorLog = nil
			srv.StartTLS()
			t.Cleanup(srv.Close)
			g, err := NewGateway(env(srv.URL, tc.ca(t, srv)), strings.NewReader(header))
			require.NoError(t, err)
			_, err = g.Send(t.Context(), s)
			require.ErrorContains(t, err, tc.want)
			assert.Zero(t, count.Load())
		})
	}
}

// A gateway has read the bearer. Go quotes what it cannot parse, so none of Go's text may be passed on.
func TestSend_NothingTheServerWroteIsInAnError(t *testing.T) {
	t.Parallel()
	s := take(t, folder(t, map[string]string{"a": "x"}))
	for name, answer := range map[string]string{
		"a status line":     bearer + "\r\n\r\n",
		"a status code":     "HTTP/1.1 " + bearer + " OK\r\n\r\n",
		"a version":         "HTTP/" + bearer + " 200 OK\r\n\r\n",
		"a header":          "HTTP/1.1 200 OK\r\n" + bearer + "\r\n\r\n",
		"Content-Length":    "HTTP/1.1 200 OK\r\nContent-Length: " + bearer + "\r\n\r\n",
		"Transfer-Encoding": "HTTP/1.1 200 OK\r\nTransfer-Encoding: " + bearer + "\r\n\r\n",
		"Location":          "HTTP/1.1 302 Found\r\nLocation: %zz" + bearer + "\r\nContent-Length: 0\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			g, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				hijacker, ok := w.(http.Hijacker)
				if !assert.True(t, ok) {
					return
				}
				conn, out, err := hijacker.Hijack()
				if !assert.NoError(t, err) {
					return
				}
				defer func() { _ = conn.Close() }()
				_, _ = out.WriteString(answer)
				assert.NoError(t, out.Flush())
			})
			line, err := g.Send(t.Context(), s)
			assert.Empty(t, line)
			require.EqualError(t, err, "the gateway's answer to the upload cannot be read; check that DRYDOCK_GATEWAY_URL "+
				"names the gateway, then run --send again")
		})
	}
	t.Run("nothing listens", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.NotFoundHandler())
		ca := pemFile(t, srv.Certificate().Raw)
		srv.Close()
		g, err := NewGateway(env(srv.URL, ca), strings.NewReader(header))
		require.NoError(t, err)
		_, err = g.Send(t.Context(), s)
		require.ErrorContains(t, err, "the connection to the gateway failed")
	})
	t.Run("the caller ends it", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		g, _ := serve(t, func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			cancel()
			<-r.Context().Done()
		})
		_, err := g.Send(ctx, s)
		require.ErrorIs(t, err, context.Canceled)
	})
	t.Run("the caller ends it between the headers and the body", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		g, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			assert.NoError(t, http.NewResponseController(w).Flush())
			<-r.Context().Done()
		})
		next := g.client.Transport
		g.client.Transport = roundTripper(func(r *http.Request) (*http.Response, error) {
			defer cancel()
			return next.RoundTrip(r)
		})
		_, err := g.Send(ctx, s)
		require.ErrorIs(t, err, context.Canceled)
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNewGateway_Refuses(t *testing.T) {
	t.Parallel()
	ca := otherCA(t)
	notPEM := filepath.Join(folder(t, map[string]string{"ca": "nothing"}), "ca")
	const url = "https://gateway.example.invalid"
	for _, tc := range []struct{ name, url, ca, stdin, want string }{
		{"no URL", "", ca, header, "DRYDOCK_GATEWAY_URL"},
		{"plain HTTP", "http://gateway.example.invalid", ca, header, "DRYDOCK_GATEWAY_URL"},
		{"a path", url + "/mcp", ca, header, "DRYDOCK_GATEWAY_URL"},
		{"user info", "https://u@gateway.example.invalid", ca, header, "DRYDOCK_GATEWAY_URL"},
		{"no CA", url, "", header, "DRYDOCK_GATEWAY_CA"},
		{"a relative CA", url, "ca.pem", header, "absolute path"},
		{"a missing CA", url, ca + ".absent", header, "not a readable file"},
		{"a CA that is not PEM", url, notPEM, header, "no PEM certificate"},
		{"nothing on stdin", url, ca, "", "no bearer on standard input"},
		{"a bare token", url, ca, bearer, "no bearer on standard input"},
		{"no Bearer scheme", url, ca, `{"Authorization":"` + bearer + `"}`, "no bearer on standard input"},
		{"a header injection", url, ca, `{"Authorization":"Bearer ` + bearer + `\r\nX: y"}`, "no bearer on standard input"},
		{"two documents", url, ca, header + header, "no bearer on standard input"},
		{"too much", url, ca, header + strings.Repeat(" ", maxBearerInput), "no bearer on standard input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := NewGateway(env(tc.url, tc.ca), strings.NewReader(tc.stdin))
			require.Nil(t, g)
			var refusal *Refusal
			require.ErrorAs(t, err, &refusal)
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), bearer)
		})
	}
	t.Run("the endpoint", func(t *testing.T) {
		g, err := NewGateway(env("https://GATEWAY.example.invalid:18443/", ca), strings.NewReader(header))
		require.NoError(t, err)
		host, port, err := net.SplitHostPort("gateway.example.invalid:18443")
		require.NoError(t, err)
		assert.Equal(t, "https://"+host+":"+port+"/snapshots", g.endpoint)
	})
}

// The three inputs, as a command with a client of its own gets them.
func TestReadGatewayInput(t *testing.T) {
	t.Parallel()
	ca := otherCA(t)
	in, err := ReadGatewayInput(env("https://GATEWAY.example.invalid:18443/", ca), strings.NewReader(header))
	require.NoError(t, err)
	assert.Equal(t, "https://gateway.example.invalid:18443", in.Origin)
	assert.Equal(t, "Bearer "+bearer, in.Authorization)
	assert.Equal(t, uint16(tls.VersionTLS12), in.TLS.MinVersion)
	assert.False(t, in.TLS.InsecureSkipVerify)
	want := x509.NewCertPool()
	certificate, err := os.ReadFile(ca) //nolint:gosec // written by this test
	require.NoError(t, err)
	require.True(t, want.AppendCertsFromPEM(certificate))
	assert.True(t, want.Equal(in.TLS.RootCAs), "that CA and no other")

	in, err = ReadGatewayInput(env("https://gateway.example.invalid", ca), strings.NewReader(""))
	var refusal *Refusal
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, GatewayInput{}, in)
}

// rawGateway serves TLS and leaves each request's body to the handler, which net/http would partly read and
// wait on for it. The connection is closed when the handler returns.
func rawGateway(t *testing.T, handle func(conn *tls.Conn, body *bufio.Reader, req *http.Request)) *Gateway {
	t.Helper()
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var open sync.WaitGroup
	t.Cleanup(func() {
		assert.NoError(t, listener.Close())
		open.Wait()
	})
	tlsListener := tls.NewListener(listener, &tls.Config{Certificates: srv.TLS.Certificates, MinVersion: tls.VersionTLS12})
	open.Go(func() {
		for {
			conn, err := tlsListener.Accept()
			if err != nil {
				return
			}
			open.Go(func() {
				defer func() { _ = conn.Close() }()
				body := bufio.NewReader(conn)
				if req, err := http.ReadRequest(body); err == nil {
					handle(conn.(*tls.Conn), body, req)
				}
			})
		}
	})
	g, err := NewGateway(env("https://"+listener.Addr().String(), pemFile(t, srv.Certificate().Raw)), strings.NewReader(header))
	require.NoError(t, err)
	return g
}

func answerNow(conn *tls.Conn, status int, body string) {
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nContent-Length: %d\r\n\r\n%s", status, http.StatusText(status), len(body), body)
}

// bigSnapshot is larger than what a connection takes in before the server reads.
func bigSnapshot(t *testing.T) *Snapshot {
	t.Helper()
	noise := make([]byte, 2<<20)
	_, err := rand.Read(noise)
	require.NoError(t, err)
	return take(t, folder(t, map[string]string{"big": string(noise)}))
}

// earlyTries is how often each status is tried, as a lost answer shows only in some sends.
const earlyTries = 8

var earlyStatuses = []int{http.StatusUnauthorized, http.StatusLengthRequired, http.StatusRequestEntityTooLarge,
	http.StatusServiceUnavailable}

// A refusal from the headers alone is reported as that refusal, every time, by a server that closes without
// reading the body.
func TestSend_AnEarlyRefusalIsHeard(t *testing.T) {
	s := bigSnapshot(t)
	for _, status := range earlyStatuses {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var asked atomic.Int32
			g := rawGateway(t, func(conn *tls.Conn, _ *bufio.Reader, req *http.Request) {
				if req.Header.Get("Expect") == "100-continue" {
					asked.Add(1)
				}
				answerNow(conn, status, "")
			})
			for range earlyTries {
				_, err := g.Send(t.Context(), s)
				require.EqualError(t, err, gatewayError(status, answer{}).Error())
			}
			assert.Equal(t, int32(earlyTries), asked.Load())
		})
	}
}

// The server here keeps reading after its answer, to see what still comes.
func TestSend_NoBodyFollowsAnEarlyRefusal(t *testing.T) {
	s := bigSnapshot(t)
	for _, status := range earlyStatuses {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			sent := make(chan int64, 1)
			g := rawGateway(t, func(conn *tls.Conn, body *bufio.Reader, _ *http.Request) {
				answerNow(conn, status, "")
				_ = conn.SetReadDeadline(time.Now().Add(time.Minute))
				n, _ := io.Copy(io.Discard, body)
				sent <- n
			})
			_, err := g.Send(t.Context(), s)
			require.EqualError(t, err, gatewayError(status, answer{}).Error())
			assert.Zero(t, <-sent)
		})
	}
}

// A server that answers while the body is on its way is heard too, though the write then fails.
func TestSend_ARefusalDuringTheBodyIsHeard(t *testing.T) {
	s := bigSnapshot(t)
	for _, status := range earlyStatuses {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			g := rawGateway(t, func(conn *tls.Conn, body *bufio.Reader, _ *http.Request) {
				// No 100 Continue: the body comes when the wait is over, and only its start is read before the
				// connection is closed under the rest.
				_, _ = io.CopyN(io.Discard, body, 64<<10)
				answerNow(conn, status, "")
			})
			g.client.Transport.(*http.Transport).ExpectContinueTimeout = time.Millisecond
			for range earlyTries {
				_, err := g.Send(t.Context(), s)
				require.EqualError(t, err, gatewayError(status, answer{}).Error())
			}
		})
	}
}

func TestSend_ABodyCutOffWithNoAnswer(t *testing.T) {
	g := rawGateway(t, func(_ *tls.Conn, body *bufio.Reader, _ *http.Request) {
		_, _ = io.CopyN(io.Discard, body, 64<<10)
	})
	g.client.Transport.(*http.Transport).ExpectContinueTimeout = time.Millisecond
	start := time.Now()
	_, err := g.Send(t.Context(), bigSnapshot(t))
	require.ErrorContains(t, err, "the connection to the gateway failed")
	assert.Less(t, time.Since(start), time.Minute, "it ends without waiting for the upload's deadline")
}

// A server that never asks for the body still gets it.
func TestSend_AServerThatIgnoresExpect(t *testing.T) {
	s := bigSnapshot(t)
	var received atomic.Int64
	g := rawGateway(t, func(conn *tls.Conn, body *bufio.Reader, req *http.Request) {
		n, _ := io.CopyN(io.Discard, body, req.ContentLength)
		received.Store(n)
		answerNow(conn, http.StatusOK, stored(s.Commit, snapshotURL(s.Commit)))
	})
	assert.Equal(t, 5*time.Second, g.client.Transport.(*http.Transport).ExpectContinueTimeout)
	start := time.Now()
	line, err := g.Send(t.Context(), s)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, time.Since(start), continueWait)
	assert.Contains(t, line, s.Commit)
	assert.Greater(t, received.Load(), int64(2<<20))
}
