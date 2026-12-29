package snapshot

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

const (
	uploadTimeout  = 61 * time.Minute // the gateway enforces the operator's upload limit, which is at most 60
	maxBearerInput = 16 << 10
	maxAnswer      = 64 << 10
)

var (
	validAuthorization = regexp.MustCompile(`^Bearer [A-Za-z0-9._~+/-]+=*$`)
	validWorkspaceURL  = regexp.MustCompile(`^https://drydock-snapshots\.kagent\.svc/[0-9a-f]{16}/([0-9a-f]{40})$`)
	// packReasons is the store's closed list of reasons; refusalSays has its own words for some.
	packReasons = []string{
		"not_a_pack", "broken_object", "not_one_commit", "has_parent", "has_tag", "bad_mode",
		"unreferenced_object", "object_too_large", "has_delta",
	}
	refusalSays = map[string]string{
		"unreferenced_object": "the pack holds an object that its commit does not use (unreferenced_object); running it again will not help, so give the operator this reason",
		"object_too_large":    "a single list of file names or set of changes in the snapshot is larger than the store can hold (object_too_large); raising the operator's limit does not help, so leave files out with --exclude or a .gitignore in the folder",
		"has_delta":           "the pack holds a delta (has_delta), which this version's packing settings never make, so it was not packed with them; report this to the operator with this reason",
	}
)

// Gateway is drydock's orchestration gateway and the bearer for one upload.
type Gateway struct {
	endpoint, authorization string
	client                  *http.Client
}

// GatewayInput is what a command needs to call drydock's gateway.
type GatewayInput struct {
	Origin, Authorization string
	TLS                   *tls.Config // trusts the CA in DRYDOCK_GATEWAY_CA and no other
}

// ReadGatewayInput reads DRYDOCK_GATEWAY_URL, DRYDOCK_GATEWAY_CA and, from stdin, the JSON that the header
// helper prints. The bearer is never taken from an argument, the environment or a file.
func ReadGatewayInput(getenv func(string) string, stdin io.Reader) (GatewayInput, error) {
	var none GatewayInput
	origin, ok := prreview.NormalizeGatewayOrigin(getenv("DRYDOCK_GATEWAY_URL"))
	if !ok {
		return none, refuse("DRYDOCK_GATEWAY_URL must be set to the gateway's bare HTTPS origin")
	}
	ca := getenv("DRYDOCK_GATEWAY_CA")
	if !filepath.IsAbs(ca) {
		return none, refuse("DRYDOCK_GATEWAY_CA must be set to the absolute path of the gateway's CA, a PEM file")
	}
	pem, err := os.ReadFile(ca) //nolint:gosec // the operator names the gateway's CA file
	if err != nil {
		return none, refuse("DRYDOCK_GATEWAY_CA is not a readable file")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return none, refuse("DRYDOCK_GATEWAY_CA holds no PEM certificate")
	}
	authorization, err := readAuthorization(stdin)
	if err != nil {
		return none, err
	}
	return GatewayInput{origin, authorization, &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}, nil
}

// NewGateway takes what ReadGatewayInput reads.
func NewGateway(getenv func(string) string, stdin io.Reader) (*Gateway, error) {
	in, err := ReadGatewayInput(getenv, stdin)
	if err != nil {
		return nil, err
	}
	return &Gateway{
		endpoint:      in.Origin + "/snapshots",
		authorization: in.Authorization,
		client: &http.Client{
			Timeout: uploadTimeout,
			// No proxy, and no connection is reused, so the POST is never replayed.
			Transport: &http.Transport{
				DisableKeepAlives:     true,
				ExpectContinueTimeout: continueWait,
				DialContext:           dialQuiet,
				TLSClientConfig:       in.TLS,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// continueWait is how long the upload waits for the server to ask for the body before it sends it anyway.
const continueWait = 5 * time.Second

// quietConn does not report a failed write. A server can answer and close while the body is still going out,
// and Go would then report the write and drop the answer. The read that follows ends the exchange instead:
// with the answer, or with an error when there is none.
type quietConn struct{ net.Conn }

func (c quietConn) Write(p []byte) (int, error) {
	_, _ = c.Conn.Write(p)
	return len(p), nil
}

func dialQuiet(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return quietConn{conn}, nil
}

func readAuthorization(r io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBearerInput+1))
	var header struct{ Authorization string }
	// The decoder's error quotes its input, so it is not passed on.
	if err != nil || len(data) > maxBearerInput || json.Unmarshal(data, &header) != nil ||
		!validAuthorization.MatchString(header.Authorization) {
		return "", refuse(`no bearer on standard input; pipe the header helper, which prints {"Authorization":"Bearer ..."}, into this command`)
	}
	return header.Authorization, nil
}

type workspace struct {
	URL    string `json:"url"`
	Commit string `json:"commit"`
}

type answer struct {
	Workspace   workspace `json:"workspace"`
	Reason      string    `json:"reason"`
	LimitMiB    int64     `json:"limit_mib"`
	EstimateMiB int64     `json:"estimate_mib"`
}

// Send uploads the snapshot with exactly one POST, never retried, and returns the workspace line.
func (g *Gateway) Send(ctx context.Context, s *Snapshot) (string, error) {
	packing, cancel := context.WithTimeout(ctx, takeTimeout)
	defer cancel()
	name, err := s.pack(packing)
	if err != nil {
		return "", tooSlow(ctx, packing, err)
	}
	pack, err := os.Open(name) //nolint:gosec // the pack in the private temporary directory
	if err != nil {
		return "", err
	}
	defer func() { _ = pack.Close() }()
	info, err := pack.Stat()
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.endpoint, pack)
	if err != nil {
		return "", err
	}
	req.ContentLength = info.Size()
	// The server is asked before the body goes, so a refusal from the headers alone is read and no body is
	// sent after it.
	req.Close = true
	req.Header.Set("Expect", "100-continue")
	req.Header.Set("Content-Type", "application/x-git-packed-objects")
	req.Header.Set("Authorization", g.authorization)
	resp, err := g.client.Do(req)
	if err != nil {
		return "", transportError(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	var a answer
	valid := err == nil && len(body) <= maxAnswer && json.Unmarshal(body, &a) == nil
	if !valid && ctx.Err() != nil {
		return "", ctx.Err()
	}
	if resp.StatusCode != http.StatusOK {
		if !valid {
			a = answer{}
		}
		return "", gatewayError(resp.StatusCode, a)
	}
	if !valid {
		return "", errors.New("the gateway's answer to the upload cannot be read; run --send again")
	}
	m := validWorkspaceURL.FindStringSubmatch(a.Workspace.URL)
	if m == nil || m[1] != s.Commit || a.Workspace.Commit != s.Commit {
		return "", errors.New("the gateway answered with a workspace that is not this snapshot; do not use it, and tell the operator")
	}
	line, err := json.Marshal(a.Workspace)
	return "workspace " + string(line), err
}

// transportError says which kind of failure ended the exchange. Go's own text can quote what the server
// wrote, and the server has read the bearer, so none of it is passed on.
func transportError(ctx context.Context, err error) error {
	var netErr net.Error
	var certificate *tls.CertificateVerificationError
	var op *net.OpError
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, &netErr) && netErr.Timeout():
		return errors.New("the upload timed out; check the gateway, then run --send again (the same content has the same commit)")
	case errors.As(err, &certificate):
		return errors.New("the gateway's certificate did not verify; check that DRYDOCK_GATEWAY_CA is the gateway's CA and that DRYDOCK_GATEWAY_URL names it")
	case errors.As(err, &op), errors.Is(err, net.ErrClosed), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return errors.New("the connection to the gateway failed; check DRYDOCK_GATEWAY_URL and that the gateway runs, then run --send again")
	}
	return errors.New("the gateway's answer to the upload cannot be read; check that DRYDOCK_GATEWAY_URL names the gateway, then run --send again")
}

// gatewayError says what to do about each answer. Nothing of the body is printed but a known reason and
// numbers.
func gatewayError(status int, a answer) error {
	var say string
	switch status {
	case http.StatusBadRequest:
		say = "the upload stopped on the way; check the connection, then run --send again"
	case http.StatusUnauthorized:
		say = "the gateway did not accept the bearer; run --send again with a new one from the header helper"
	case http.StatusForbidden:
		say = "this identity may not upload; ask the operator to add it to orchestration.allowedSubjects"
	case http.StatusNotFound:
		say = "no snapshot store is there; check DRYDOCK_GATEWAY_URL, or ask the operator to install the store (orchestration.snapshotImage)"
	case http.StatusMethodNotAllowed:
		say = "the gateway refused the method; check that the gateway and this command are from the same drydock version"
	case http.StatusLengthRequired:
		say = "the gateway got no Content-Length; reach it without a proxy that removes the header"
	case http.StatusRequestEntityTooLarge:
		say = "the snapshot is too large; leave files out with --exclude or a .gitignore in the folder, then preview and send again"
		if a.LimitMiB > 0 && a.EstimateMiB > 0 {
			say += fmt.Sprintf(" (limit %d MiB, this snapshot about %d MiB)", a.LimitMiB, a.EstimateMiB)
		}
	case http.StatusUnprocessableEntity:
		reason := "no known reason"
		if i := slices.Index(packReasons, a.Reason); i >= 0 {
			reason = packReasons[i]
		}
		say = refusalSays[reason]
		if say == "" {
			say = "the store refused the pack (" + reason + "); running it again will not help, so give the operator this reason"
		}
	case http.StatusBadGateway:
		say = "the store did not answer in time, or the upload took longer than orchestration.snapshotUploadMinutes, as a " +
			"large folder on a slow connection can; leave files out, or ask the operator to raise that limit or to check " +
			"deployment drydock-snapshots, then run --send again"
	case http.StatusServiceUnavailable:
		say = "the store is busy; wait, then run --send again"
	case http.StatusInsufficientStorage:
		say = "the store is full; wait for older snapshots to expire, or ask the operator to restart drydock-snapshots or raise orchestration.snapshotStorageMiB"
	default:
		say = "an unexpected answer; check the gateway, then run --send again"
	}
	return fmt.Errorf("the upload was refused with status %d: %s", status, say)
}
