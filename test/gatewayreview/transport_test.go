package gatewayreview

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

const (
	reviewerRoute = "/agents/kagent/review"
	sampleRoute   = "/agents/kagent/sample"
	triageRoute   = "/agents/kagent/triage"
	cardSuffix    = "/.well-known/agent-card.json"
	mcpRoute      = "/mcp"
	edgeHeader    = "X-Drydock-Edge"
	runHeader     = "X-Drydock-Acceptance-ID"
	maxReply      = 512 << 10
)

var bearerValue = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

func gatewayOrigin(raw string) (string, error) {
	origin, ok := prreview.NormalizeGatewayOrigin(raw)
	if !ok {
		return "", errors.New("DRYDOCK_GATEWAY_URL must be a bare HTTPS origin")
	}
	return origin, nil
}

type gatewayTransport struct {
	base      http.RoundTripper
	authority string
	bearer    string
	runID     string
}

func (g gatewayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !g.permits(req) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("request is outside the gateway acceptance routes")
	}
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+g.bearer)
	r.Header.Set(runHeader, g.runID)
	res, err := g.base.RoundTrip(r)
	if err != nil {
		return nil, errors.New("gateway HTTPS request failed")
	}
	if res.StatusCode >= http.StatusMultipleChoices && res.StatusCode < http.StatusBadRequest {
		_ = res.Body.Close()
		return nil, errors.New("gateway redirect refused")
	}
	if markers := res.Header.Values(edgeHeader); len(markers) != 1 || markers[0] != "agentgateway" {
		_ = res.Body.Close()
		return nil, errors.New("gateway response lacked the required edge marker")
	}
	res.Body = http.MaxBytesReader(nil, res.Body, maxReply)
	return res, nil
}

func (g gatewayTransport) permits(r *http.Request) bool {
	if r.URL.Scheme != "https" || r.URL.Host != g.authority || (r.Host != "" && r.Host != g.authority) ||
		r.URL.User != nil || r.URL.RawPath != "" || r.URL.ForceQuery || r.URL.RawQuery != "" ||
		r.URL.Fragment != "" || r.URL.Opaque != "" {
		return false
	}
	switch r.URL.Path {
	case reviewerRoute + cardSuffix, sampleRoute + cardSuffix, triageRoute + cardSuffix:
		return r.Method == http.MethodGet
	case reviewerRoute:
		return r.Method == http.MethodPost
	case mcpRoute:
		return r.Method == http.MethodPost || r.Method == http.MethodGet
	default:
		return false
	}
}

func gatewayClient(base http.RoundTripper, origin, bearer, runID string) *http.Client {
	return &http.Client{
		Transport: gatewayTransport{base: base, authority: strings.TrimPrefix(origin, "https://"), bearer: bearer, runID: runID},
		Timeout:   30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
