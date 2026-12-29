package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/HMetcalfeW/drydock/internal/patch"
	"github.com/HMetcalfeW/drydock/internal/prreview"
)

const (
	pageBytes      = 1 << 20 // the most get_task gives in one page through the gateway
	maxAnswer      = 8 << 20 // the gateway's own bound on one reply
	maxBearerInput = 16 << 10
	requestTimeout = 2 * time.Minute // over the 90 seconds the gateway gives a call
)

var validAuthorization = regexp.MustCompile(`^Bearer [A-Za-z0-9._~+/-]+=*$`)

// gateway is drydock's orchestration gateway and the bearer for one fetch.
type gateway struct {
	endpoint, authorization string
	transport               http.RoundTripper
}

// newGateway reads DRYDOCK_GATEWAY_URL, DRYDOCK_GATEWAY_CA and, from stdin, the JSON that the header helper
// prints, by the rules of drydock-snapshot. The bearer is never taken from an argument, the environment or a
// file.
func newGateway(getenv func(string) string, stdin io.Reader) (*gateway, error) {
	origin, ok := prreview.NormalizeGatewayOrigin(getenv("DRYDOCK_GATEWAY_URL"))
	if !ok {
		return nil, errors.New("DRYDOCK_GATEWAY_URL must be set to the gateway's bare HTTPS origin")
	}
	ca := getenv("DRYDOCK_GATEWAY_CA")
	if !filepath.IsAbs(ca) {
		return nil, errors.New("DRYDOCK_GATEWAY_CA must be set to the absolute path of the gateway's CA, a PEM file")
	}
	pem, err := os.ReadFile(ca) //nolint:gosec // the operator names the gateway's CA file
	if err != nil {
		return nil, errors.New("DRYDOCK_GATEWAY_CA is not a readable file")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("DRYDOCK_GATEWAY_CA holds no PEM certificate")
	}
	var input struct{ Authorization string }
	raw, err := io.ReadAll(io.LimitReader(stdin, maxBearerInput+1))
	// The decoder's error is not passed on: it can quote what it read.
	if err != nil || len(raw) > maxBearerInput || json.Unmarshal(raw, &input) != nil ||
		!validAuthorization.MatchString(input.Authorization) {
		return nil, errors.New("no bearer on standard input; pipe the header helper, which prints " +
			`{"Authorization":"Bearer ..."}, into this command`)
	}
	return &gateway{
		endpoint:      origin + "/mcp",
		authorization: input.Authorization,
		// No proxy.
		transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	}, nil
}

// boundary is the one way out of an MCP session: it sends the bearer to the gateway's endpoint and nowhere
// else, bounds each reply, and keeps what is needed to say why a call failed.
type boundary struct {
	gateway *gateway
	status  atomic.Int32 // of the last reply
	over    atomic.Bool  // a reply passed maxAnswer
}

// RoundTrip implements http.RoundTripper.
func (b *boundary) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != b.gateway.endpoint {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("not the gateway's endpoint")
	}
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", b.gateway.authorization)
	resp, err := b.gateway.transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	b.status.Store(int32(resp.StatusCode)) //nolint:gosec // an HTTP status has three digits
	resp.Body = bounded{http.MaxBytesReader(nil, resp.Body, maxAnswer), &b.over}
	return resp, nil
}

type bounded struct {
	io.ReadCloser
	over *atomic.Bool
}

func (r bounded) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	var large *http.MaxBytesError
	if errors.As(err, &large) {
		r.over.Store(true)
	}
	return n, err
}

// failure says why a call did not work, without Go's own error text, which can quote what the server sent.
func (b *boundary) failure() error {
	switch status := int(b.status.Load()); {
	case b.over.Load():
		return fmt.Errorf("the gateway's answer is over %d MiB", maxAnswer>>20)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("the gateway refused the bearer (HTTP %d)", status)
	case status == http.StatusTooManyRequests:
		return errors.New("the gateway has no free call (HTTP 429); run the command again")
	case status >= http.StatusMultipleChoices:
		return fmt.Errorf("the gateway answered HTTP %d", status)
	}
	return errors.New("could not read from the gateway")
}

// read asks get_task for each page of the task in turn and hands it to record. get_task only reads, so
// nothing here can run a task, or anything else, a second time.
func (g *gateway) read(ctx context.Context, sessionID, taskID string, record *patch.Record) error {
	edge := &boundary{gateway: g}
	client := mcp.NewClient(&mcp.Implementation{Name: "drydock-patch-fetch", Version: "1.0"},
		&mcp.ClientOptions{Logger: slog.New(slog.DiscardHandler)})
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: g.endpoint,
		HTTPClient: &http.Client{
			Transport:     edge,
			Timeout:       requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
		MaxEventSize:         maxAnswer,
	}, nil)
	if err != nil {
		return edge.failure()
	}
	defer func() { _ = session.Close() }()
	for {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_task", Arguments: map[string]any{
			"session_id": sessionID, "task_id": taskID, "from_item": record.From(), "max_bytes": pageBytes,
		}})
		if err != nil {
			return edge.failure()
		}
		// The words of a tool's error are not passed on; its code is one of a closed list.
		if result.IsError {
			if result.Meta["kagent.dev/error-code"] == "not_found" {
				return errors.New("the gateway found no such session and task")
			}
			return errors.New("get_task failed")
		}
		content, _ := json.Marshal(result.StructuredContent) // decoded from JSON, so it encodes
		done, err := record.Add(content)
		if err != nil || done {
			return err
		}
	}
}
