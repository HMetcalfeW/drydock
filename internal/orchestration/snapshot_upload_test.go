package orchestration

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unreadBody fails the test when a byte of it is asked for.
type unreadBody struct{ t *testing.T }

func (b unreadBody) Read([]byte) (int, error) {
	b.t.Error("the body was read")
	return 0, io.EOF
}

type countedBody struct{ read atomic.Int64 }

func (b *countedBody) Read(p []byte) (int, error) {
	b.read.Add(int64(len(p)))
	return len(p), nil
}

const uploadOK = `{"commit":"` + localCommit + `","files":3,"bytes":4096}`

// storeTakes reads the whole pack, then answers.
func storeTakes(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		reply(status, body)(w, r)
	}
}

func newUploadFilter(t *testing.T, storeURL string, mutate ...func(*Config)) *filter {
	t.Helper()
	cfg := fixtureConfig()
	cfg.SnapshotStore = storeURL
	for _, m := range mutate {
		m(&cfg)
	}
	h, err := New(cfg, fixtureReview, "http://controller.fixture.test", recordingClient(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("an upload reached the controller")
	})))
	require.NoError(t, err)
	t.Cleanup(h.(*filter).CloseIdleConnections)
	return h.(*filter)
}

func uploadTo(t *testing.T, store http.HandlerFunc, mutate ...func(*Config)) *filter {
	t.Helper()
	srv := httptest.NewServer(store)
	t.Cleanup(srv.Close)
	return newUploadFilter(t, srv.URL, mutate...)
}

func uploadRequest(ctx context.Context, method, token string, body io.Reader, length int64) *http.Request {
	r := httptest.NewRequestWithContext(ctx, method, snapshotsPath, body)
	r.ContentLength = length
	if length >= 0 {
		r.Header.Set("Content-Length", strconv.FormatInt(length, 10))
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

func serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func upload(t *testing.T, h http.Handler, pack string) *httptest.ResponseRecorder {
	t.Helper()
	return serve(h, uploadRequest(t.Context(), http.MethodPost, testTokenA, strings.NewReader(pack), int64(len(pack))))
}

func testFingerprintOf(h *filter) string {
	return principalFingerprint(h.publicOrigin, makeTestIdentity(testSubject, testTokenA+"-uid"))
}

func TestUploadRelaysThePack(t *testing.T) {
	t.Parallel()
	pack := strings.Repeat("PACK", 100<<10)
	var h *filter
	h = uploadTo(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/snapshots/"+testFingerprintOf(h), r.URL.Path)
		assert.Empty(t, r.URL.RawQuery)
		assert.Equal(t, int64(len(pack)), r.ContentLength)
		assert.Equal(t, snapshotPackType, r.Header.Get("Content-Type"))
		assert.Empty(t, r.Header.Get("Authorization"), "the caller's bearer stays at the filter")
		assert.Empty(t, r.Header.Get("X-Extra"), "nothing of the caller's head is relayed")
		got, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, pack, string(got))
		reply(http.StatusOK, uploadOK)(w, r)
	})
	r := uploadRequest(t.Context(), http.MethodPost, testTokenA, strings.NewReader(pack), int64(len(pack)))
	r.Header.Set("X-Extra", "fingerprint=ffffffffffffffff")
	w := serve(h, r)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	assert.JSONEq(t, `{"workspace":{"url":"https://drydock-snapshots.kagent.svc/`+testFingerprintOf(h)+`/`+localCommit+
		`","commit":"`+localCommit+`"},"files":3,"bytes":4096}`, w.Body.String())
}

func TestUploadAnswers(t *testing.T) {
	t.Parallel()
	const unavailable = `{"error":"store_unavailable"}`
	type answer struct {
		name, body, want   string
		status, wantStatus int
	}
	refused := func(name string, status int, body string) answer {
		return answer{name, body, unavailable, status, http.StatusBadGateway}
	}
	cases := []answer{
		{"too large", `{"error":"too_large","limit_mib":128,"estimate_mib":200}`, `{"error":"too_large","limit_mib":128,"estimate_mib":200}`, 413, 413},
		{"too large with negative numbers", `{"error":"too_large","limit_mib":-1,"estimate_mib":-2}`, `{"error":"too_large"}`, 413, 413},
		{"a reason is not passed on a too_large", `{"error":"too_large","reason":"SERVER-TEXT-7731"}`, `{"error":"too_large"}`, 413, 413},
		{"store full", `{"error":"store_full","reason":"SERVER-TEXT-7731"}`, `{"error":"store_full"}`, 507, 507},
		{"store busy", `{"error":"store_busy","limit_mib":1}`, `{"error":"store_busy"}`, 503, 503},
		refused("a reason not in the list", 422, `{"error":"invalid_snapshot","reason":"SERVER-TEXT-7731"}`),
		refused("no reason", 422, `{"error":"invalid_snapshot"}`),
		refused("another code with a known status", 422, `{"error":"SERVER-TEXT-7731","reason":"bad_mode"}`),
		refused("a known code with another status", 500, `{"error":"store_full"}`),
		refused("another 503", 503, `{"error":"not_ready"}`),
		refused("a length the store wanted", 411, `{"error":"length_required"}`),
		refused("not found", 404, `{"error":"not_found"}`),
		refused("a server error in text", 500, serverText),
		refused("an answer that is not JSON", 200, serverText),
		refused("no commit", 200, `{"files":1,"bytes":1}`),
		refused("an upper-case commit", 200, `{"commit":"`+strings.ToUpper(localCommit)+`","files":1,"bytes":1}`),
		refused("a commit with a path", 200, `{"commit":"`+localCommit+`/..","files":1,"bytes":1}`),
		refused("negative files", 200, `{"commit":"`+localCommit+`","files":-1,"bytes":1}`),
		refused("negative bytes", 200, `{"commit":"`+localCommit+`","files":1,"bytes":-1}`),
		refused("an answer too long", 200, uploadOK+strings.Repeat(" ", maxStoreReply)),
		refused("a created status", 201, uploadOK),
	}
	for _, reason := range []string{"not_a_pack", "broken_object", "not_one_commit", "has_parent", "has_tag", "bad_mode", "unreferenced_object", "object_too_large", "has_delta"} {
		body := `{"error":"invalid_snapshot","reason":"` + reason + `"}`
		cases = append(cases, answer{reason, body, body, 422, 422})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger, logs := captureLogger()
			h := uploadTo(t, storeTakes(tc.status, tc.body), func(c *Config) { c.Logger = logger })
			w := upload(t, h, "PACK")
			assert.Equal(t, tc.wantStatus, w.Code)
			assert.JSONEq(t, tc.want, w.Body.String())
			assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
			assert.Equal(t, tc.want == unavailable, strings.Contains(logs.String(), `"op":"`+opSnapshotPut+`"`))
			assert.NotContains(t, logs.String(), serverText)
		})
	}
}

func TestUploadStoreNotReached(t *testing.T) {
	t.Parallel()
	followed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the store's redirect was followed")
	}))
	t.Cleanup(followed.Close)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	var redirects atomic.Int64
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirects.Add(1)
		// A 302, which a client follows even with a body that it cannot send again.
		http.Redirect(w, r, followed.URL, http.StatusFound)
	}))
	t.Cleanup(redirecting.Close)
	var dropped atomic.Int64
	dropping := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		dropped.Add(1)
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(dropping.Close)
	for _, tc := range []struct{ name, url string }{
		{"a redirect", redirecting.URL},
		{"nothing listens", gone.URL},
		{"a dropped connection", dropping.URL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := upload(t, newUploadFilter(t, tc.url), "PACK")
			assert.Equal(t, http.StatusBadGateway, w.Code)
			assert.JSONEq(t, `{"error":"store_unavailable"}`, w.Body.String())
		})
	}
	assert.Equal(t, int64(1), redirects.Load())
	assert.Equal(t, int64(1), dropped.Load(), "no retry")
}

// The same bearers get the same answers as on /mcp, and none of them has a byte of the body read.
func TestUploadNeedsTheCaller(t *testing.T) {
	t.Parallel()
	store := func(http.ResponseWriter, *http.Request) { t.Error("the store was asked") }
	with, without := uploadTo(t, store), newUploadFilter(t, "")
	for _, token := range []string{"", "expired", "wrong-audience", "empty-uid", "review-error", "unknown", "unavailable"} {
		t.Run("bearer "+token, func(t *testing.T) {
			mcp := serve(with, fixtureRequest(http.MethodPost, "/mcp", token, "{}"))
			require.NotEqual(t, http.StatusOK, mcp.Code)
			for _, h := range []*filter{with, without} {
				w := serve(h, uploadRequest(t.Context(), http.MethodPost, token, unreadBody{t}, 4))
				assert.Equal(t, mcp.Code, w.Code)
				assert.Equal(t, mcp.Header(), w.Header())
				assert.Equal(t, mcp.Body.String(), w.Body.String())
			}
		})
	}
	t.Run("without a store the path is as unknown as any other", func(t *testing.T) {
		other := serve(without, fixtureRequest(http.MethodPost, "/nothing", testTokenA, ""))
		w := serve(without, uploadRequest(t.Context(), http.MethodPost, testTokenA, unreadBody{t}, 4))
		assert.Equal(t, http.StatusNotFound, w.Code)
		assert.Equal(t, other.Code, w.Code)
		assert.Equal(t, other.Body.String(), w.Body.String())
	})
}

func TestUploadRefusedFromItsHead(t *testing.T) {
	t.Parallel()
	const limit = int64(1) << 20
	for _, tc := range []struct {
		name, method string
		length       int64
		noHeader     bool
		status       int
		body         string
	}{
		{"a GET", http.MethodGet, 4, false, 405, `{"error":"method_not_allowed"}`},
		{"a PUT", http.MethodPut, 4, false, 405, `{"error":"method_not_allowed"}`},
		{"a chunked body", http.MethodPost, -1, false, 411, `{"error":"length_required"}`},
		{"no declared length", http.MethodPost, 0, true, 411, `{"error":"length_required"}`},
		{"a byte over the limit", http.MethodPost, limit + 1, false, 413, `{"error":"too_large","limit_mib":1,"estimate_mib":2}`},
		{"far over the limit", http.MethodPost, 5 * limit, false, 413, `{"error":"too_large","limit_mib":1,"estimate_mib":5}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := uploadTo(t, func(http.ResponseWriter, *http.Request) { t.Error("the store was asked") },
				func(c *Config) { c.MaxRepositoryMiB = 1 })
			r := uploadRequest(t.Context(), tc.method, testTokenA, unreadBody{t}, tc.length)
			if tc.noHeader {
				r.Header.Del("Content-Length")
			}
			w := serve(h, r)
			assert.Equal(t, tc.status, w.Code)
			assert.JSONEq(t, tc.body, w.Body.String())
			assert.Equal(t, "close", w.Header().Get("Connection"))
			assert.Equal(t, tc.status == 405, w.Header().Get("Allow") == http.MethodPost)
		})
	}
	t.Run("the limit itself is accepted", func(t *testing.T) {
		t.Parallel()
		var got atomic.Int64
		h := uploadTo(t, func(w http.ResponseWriter, r *http.Request) {
			n, _ := io.Copy(io.Discard, r.Body)
			got.Store(n)
			reply(http.StatusOK, uploadOK)(w, r)
		}, func(c *Config) { c.MaxRepositoryMiB = 1 })
		w := upload(t, h, strings.Repeat("x", int(limit)))
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, limit, got.Load())
	})
	t.Run("another path is not the upload's", func(t *testing.T) {
		t.Parallel()
		h := uploadTo(t, func(http.ResponseWriter, *http.Request) { t.Error("the store was asked") })
		for _, path := range []string{"/snapshots/", "/snapshots/0123456789abcdef", "/snapshots?x=1", "/Snapshots"} {
			assert.Equal(t, http.StatusNotFound, serve(h, fixtureRequest(http.MethodPost, path, testTokenA, "PACK")).Code, path)
		}
	})
}

func TestUploadLogsNoNameAndNoBearer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		store  http.HandlerFunc
		fields []string
	}{
		{"stored", storeTakes(http.StatusOK, uploadOK), []string{`"status":200`, `"commit":"` + localCommit + `"`, `"files":3`, `"bytes":4096`}},
		{"refused", storeTakes(http.StatusInsufficientStorage, `{"error":"store_full"}`), []string{`"status":507`, `"commit":""`, `"files":0`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger, logs := captureLogger()
			h := uploadTo(t, tc.store, func(c *Config) { c.Logger = logger })
			upload(t, h, "secret-folder-name/notes.txt")
			text := logs.String()
			assert.Equal(t, 1, strings.Count(text, "\n"), text)
			for _, field := range append(tc.fields, `"msg":"snapshot upload"`, `"fingerprint":"`+testFingerprintOf(h)+`"`, `"duration":`) {
				assert.Contains(t, text, field)
			}
			assert.NotContains(t, text, "secret-folder-name")
			assert.NotContains(t, text, testTokenA)
		})
	}
}

// Only an upload has the upload's deadline; every other call keeps its own.
func TestUploadDeadline(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		minutes int
		want    time.Duration
	}{
		{"by default", 0, 10 * time.Minute},
		{"as set", 60, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := uploadTo(t, storeTakes(http.StatusOK, uploadOK), func(c *Config) { c.Limits.SnapshotUploadMinutes = tc.minutes })
			var upload, other time.Duration
			left := func(into *time.Duration, next http.RoundTripper) http.RoundTripper {
				return roundTripFunc(func(r *http.Request) (*http.Response, error) {
					deadline, ok := r.Context().Deadline()
					assert.True(t, ok)
					*into = time.Until(deadline)
					return next.RoundTrip(r)
				})
			}
			h.snapshots.client.Transport = left(&upload, h.snapshots.client.Transport)
			h.client.Transport = left(&other, recordingTransport{reply(http.StatusOK, "{}")})

			serve(h, uploadRequest(t.Context(), http.MethodPost, testTokenA, strings.NewReader("PACK"), 4))
			assert.InDelta(t, tc.want, upload, float64(5*time.Second))
			serve(h, fixtureRequest(http.MethodGet, testRoute+cardSuffix, testTokenA, ""))
			assert.InDelta(t, RequestTimeout, other, float64(5*time.Second))
		})
	}
}

func TestSnapshotStoreSettings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, store string
		minutes     int
		ok          bool
	}{
		{"none", "", 0, true},
		{"a Service", "http://drydock-snapshots.kagent:8080", 0, true},
		{"the longest upload", "http://store.fixture.test", 60, true},
		{"too long an upload", "http://store.fixture.test", 61, false},
		{"a negative upload", "http://store.fixture.test", -1, false},
		{"https", "https://store.fixture.test", 0, false},
		{"no scheme", "store.fixture.test", 0, false},
		{"a path", "http://store.fixture.test/snapshots", 0, false},
		{"a query", "http://store.fixture.test?x=1", 0, false},
		{"user information", "http://u@store.fixture.test", 0, false},
		{"no host", "http://", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := fixtureConfig()
			cfg.SnapshotStore, cfg.Limits.SnapshotUploadMinutes = tc.store, tc.minutes
			h, err := New(cfg, fixtureReview, "http://controller.fixture.test", &http.Client{})
			require.Equal(t, tc.ok, err == nil, "%v", err)
			if !tc.ok || tc.store == "" {
				return
			}
			transport, ok := h.(*filter).snapshots.client.Transport.(*http.Transport)
			require.True(t, ok)
			assert.Nil(t, transport.Proxy)
			assert.Equal(t, snapshotIdle, h.(*filter).snapshots.idle)
		})
	}
}

// With a store that takes the head of the request and no more, the filter stops asking the caller for more after its copy buffers: what
// it holds does not grow with the body.
func TestUploadDoesNotBufferTheBody(t *testing.T) {
	t.Parallel()
	const length = int64(1) << 30
	h := newUploadFilter(t, "http://store.fixture.test", func(c *Config) { c.MaxRepositoryMiB = 1024 })
	store, filterSide := net.Pipe() // no buffer: an unread write blocks
	t.Cleanup(func() { _ = store.Close() })
	h.snapshots.client.Transport.(*http.Transport).DialContext = func(context.Context, string, string) (net.Conn, error) {
		return filterSide, nil
	}
	head := make(chan int64, 1)
	go func() {
		req, err := http.ReadRequest(bufio.NewReader(store))
		if err != nil {
			close(head)
			return
		}
		head <- req.ContentLength
	}()
	ctx, cancel := context.WithCancel(t.Context())
	body := &countedBody{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		serve(h, uploadRequest(ctx, http.MethodPost, testTokenA, body, length))
	}()
	select {
	case got := <-head:
		require.Equal(t, length, got)
	case <-time.After(5 * time.Second):
		t.Fatal("the store got no request")
	}
	require.Eventually(t, func() bool { return body.read.Load() > 0 }, 5*time.Second, time.Millisecond)
	assert.Never(t, func() bool { return body.read.Load() > 128<<10 }, 300*time.Millisecond, 10*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the upload did not end with its request")
	}
}

// One upload at a time, the next refused before its body is read.
func TestUploadOneAtATime(t *testing.T) {
	t.Parallel()
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	h := uploadTo(t, func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-release
		storeTakes(http.StatusOK, uploadOK)(w, r)
	})
	first := make(chan int)
	go func() { first <- upload(t, h, "PACK").Code }()
	<-arrived
	w := serve(h, uploadRequest(t.Context(), http.MethodPost, testTokenA, unreadBody{t}, 4))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.JSONEq(t, `{"error":"store_busy"}`, w.Body.String())
	assert.Equal(t, "close", w.Header().Get("Connection"))
	other := serve(h, uploadRequest(t.Context(), http.MethodPost, testTokenB, unreadBody{t}, 4))
	assert.Equal(t, http.StatusServiceUnavailable, other.Code, "the cap is the filter's, not a caller's")
	assert.Equal(t, http.StatusNoContent, serve(h, fixtureRequest(http.MethodGet, "/readyz", "", "")).Code)
	close(release)
	assert.Equal(t, http.StatusOK, <-first)
	assert.Equal(t, http.StatusOK, upload(t, h, "PACK").Code, "the slot is free again")
}

func TestUploadTakesNoCallPlace(t *testing.T) {
	t.Parallel()
	h := uploadTo(t, storeTakes(http.StatusOK, uploadOK))
	for range cap(h.calls) {
		h.calls <- struct{}{}
	}
	assert.Equal(t, http.StatusOK, upload(t, h, "PACK").Code)
	assert.Equal(t, http.StatusTooManyRequests, serve(h, fixtureRequest(http.MethodPost, "/mcp", testTokenA, "{}")).Code)
}

// uploadServer serves the filter on a real socket, where its read and write deadlines are real.
type uploadServer struct {
	*httptest.Server
	h *filter
	// got is what the store received of the last upload, and whole whether it received all it was promised.
	got   atomic.Int64
	whole atomic.Bool
}

func newUploadServer(t *testing.T, serverTimeout time.Duration) *uploadServer {
	t.Helper()
	s := &uploadServer{}
	s.h = uploadTo(t, func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		s.got.Store(n)
		s.whole.Store(err == nil)
		reply(http.StatusOK, uploadOK)(w, r)
	})
	s.Server = httptest.NewUnstartedServer(s.h)
	s.Config.ReadTimeout, s.Config.WriteTimeout = serverTimeout, serverTimeout
	s.Start()
	t.Cleanup(s.Close)
	return s
}

// dial sends the head of an upload and the first bytes of its body, by hand.
func (s *uploadServer) dial(t *testing.T, length int, sent string) *net.TCPConn {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", s.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = fmt.Fprintf(conn, "POST /snapshots HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s",
		testHost, testTokenA, length, sent)
	require.NoError(t, err)
	tcp, ok := conn.(*net.TCPConn)
	require.True(t, ok)
	return tcp
}

func answerOf(t *testing.T, conn net.Conn) (int, string) {
	t.Helper()
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// send uploads pack and expects it stored, as after any upload that has ended.
func (s *uploadServer) send(t *testing.T, pack string) {
	t.Helper()
	status, body := answerOf(t, s.dial(t, len(pack), pack))
	assert.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, int64(len(pack)), s.got.Load())
}

func TestUploadOnARealConnection(t *testing.T) {
	t.Parallel()

	t.Run("an upload outlasts the server's read and write timeouts", func(t *testing.T) {
		s := newUploadServer(t, 500*time.Millisecond)
		conn := s.dial(t, 6, "")
		for range 6 {
			time.Sleep(150 * time.Millisecond)
			_, err := conn.Write([]byte("x"))
			require.NoError(t, err)
		}
		status, body := answerOf(t, conn)
		assert.Equal(t, http.StatusOK, status, body)
		assert.Equal(t, int64(6), s.got.Load())
	})

	t.Run("a connection takes a second upload", func(t *testing.T) {
		s := newUploadServer(t, 0)
		conn := s.dial(t, 4, "PACK")
		status, _ := answerOf(t, conn)
		require.Equal(t, http.StatusOK, status)
		_, err := fmt.Fprintf(conn, "POST /snapshots HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: 4\r\n\r\nPACK", testHost, testTokenA)
		require.NoError(t, err)
		status, _ = answerOf(t, conn)
		assert.Equal(t, http.StatusOK, status)
	})

	t.Run("a body that stalls ends soon and frees the slot", func(t *testing.T) {
		s := newUploadServer(t, 0)
		s.h.snapshots.idle = 200 * time.Millisecond
		conn := s.dial(t, 100, "PACK")
		start := time.Now()
		status, body := answerOf(t, conn)
		assert.Less(t, time.Since(start), 5*time.Second)
		assert.Equal(t, http.StatusBadRequest, status)
		assert.JSONEq(t, `{"error":"bad_request"}`, body)
		s.send(t, "PACK")
	})

	t.Run("an upload over its deadline is ended", func(t *testing.T) {
		s := newUploadServer(t, 0)
		s.h.snapshots.uploadLimit = 300 * time.Millisecond
		status, body := answerOf(t, s.dial(t, 100, "PACK"))
		assert.Equal(t, http.StatusBadGateway, status)
		assert.JSONEq(t, `{"error":"store_unavailable"}`, body)
		s.h.snapshots.uploadLimit = time.Minute
		s.send(t, "PACK")
	})

	// The transport reads a finished body once more. A deadline set for that read would end the request while
	// the store still checks the pack.
	t.Run("a store that takes longer than the idle limit to answer a whole body", func(t *testing.T) {
		s := newUploadServer(t, 0)
		s.h.snapshots.idle = 200 * time.Millisecond
		store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			time.Sleep(4 * s.h.snapshots.idle)
			reply(http.StatusOK, uploadOK)(w, r)
		}))
		t.Cleanup(store.Close)
		s.h.snapshots.origin = store.URL
		status, body := answerOf(t, s.dial(t, 4, "PACK"))
		assert.Equal(t, http.StatusOK, status, body)
	})

	t.Run("a body shorter than declared", func(t *testing.T) {
		s := newUploadServer(t, 0)
		conn := s.dial(t, 100, "PACK")
		require.NoError(t, conn.CloseWrite())
		status, _ := answerOf(t, conn)
		assert.Equal(t, http.StatusBadRequest, status)
		assert.False(t, s.whole.Load(), "the store saw a broken body")
		s.send(t, "PACK")
	})

	t.Run("a body longer than declared is cut at the declared length", func(t *testing.T) {
		s := newUploadServer(t, 0)
		status, _ := answerOf(t, s.dial(t, 4, "PACKAGE"))
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, int64(4), s.got.Load())
	})

	t.Run("an empty body is declared empty to the store", func(t *testing.T) {
		s := newUploadServer(t, 0)
		var length atomic.Int64
		length.Store(-2)
		store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			length.Store(r.ContentLength)
			reply(http.StatusUnprocessableEntity, `{"error":"invalid_snapshot","reason":"not_a_pack"}`)(w, r)
		}))
		t.Cleanup(store.Close)
		s.h.snapshots.origin = store.URL
		status, _ := answerOf(t, s.dial(t, 0, ""))
		assert.Equal(t, http.StatusUnprocessableEntity, status)
		assert.Zero(t, length.Load())
	})

	t.Run("a second upload is answered before it has sent its body", func(t *testing.T) {
		s := newUploadServer(t, 0)
		first := s.dial(t, 8, "PACK")
		require.Eventually(t, func() bool {
			if s.h.snapshots.uploading.TryLock() {
				s.h.snapshots.uploading.Unlock()
				return false
			}
			return true
		}, 5*time.Second, 5*time.Millisecond)
		status, body := answerOf(t, s.dial(t, 1<<20, ""))
		assert.Equal(t, http.StatusServiceUnavailable, status)
		assert.JSONEq(t, `{"error":"store_busy"}`, body)
		_, err := first.Write([]byte("PACK"))
		require.NoError(t, err)
		status, _ = answerOf(t, first)
		assert.Equal(t, http.StatusOK, status)
	})

	t.Run("a store that answers before the body has come is passed on at once", func(t *testing.T) {
		s := newUploadServer(t, 0)
		store := httptest.NewServer(reply(http.StatusInsufficientStorage, `{"error":"store_full"}`))
		t.Cleanup(store.Close)
		s.h.snapshots.origin = store.URL
		conn := s.dial(t, 8<<20, strings.Repeat("x", 64<<10))
		start := time.Now()
		status, body := answerOf(t, conn)
		assert.Less(t, time.Since(start), 5*time.Second, "not after the idle limit")
		assert.Equal(t, http.StatusInsufficientStorage, status)
		assert.JSONEq(t, `{"error":"store_full"}`, body)
	})
}
