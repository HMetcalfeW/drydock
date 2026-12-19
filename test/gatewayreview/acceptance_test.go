package gatewayreview

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

const (
	mockMode  = "mock"
	liveMode  = "live"
	maxBearer = 8 << 10
	baseSHA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	headSHA   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	mockReply = "DRYDOCK-MOCK-OK model=claude-opus-5-5"
	prompt    = `{"base":"` + baseSHA + `","head":"` + headSHA + `","criteria":"Report only defects in the changed code. This is synthetic public test input.",` +
		`"diff":"--- a/add.go\n+++ b/add.go\n@@ -1 +1 @@\n-func add(a, b int) int { return a - b }\n+func add(a, b int) int { return a + b }\n",` +
		`"head_files":[{"path":"add.go","numbered_lines":"1 | func add(a, b int) int { return a + b }\n"}]}`
)

type acceptance struct {
	mode      string
	owner     gateway
	other     gateway
	control   taskRef
	interval  time.Duration
	messageID string
}

func loadAcceptance(mode string, lookup func(string) string, rt http.RoundTripper, runID string) (acceptance, error) {
	if mode != mockMode && mode != liveMode {
		return acceptance{}, errors.New("DRYDOCK_GATEWAY_REVIEW must be mock or live")
	}
	origin, err := gatewayOrigin(lookup("DRYDOCK_GATEWAY_URL"))
	if err != nil {
		return acceptance{}, err
	}
	owner := lookup("DRYDOCK_GATEWAY_TOKEN")
	other := lookup("DRYDOCK_GATEWAY_OTHER_TOKEN")
	if len(owner) > maxBearer || len(other) > maxBearer || !bearerValue.MatchString(owner) || !bearerValue.MatchString(other) || owner == other {
		return acceptance{}, errors.New("DRYDOCK_GATEWAY_TOKEN and DRYDOCK_GATEWAY_OTHER_TOKEN must be distinct bearer values")
	}
	control := taskRef{ID: lookup("DRYDOCK_GATEWAY_OTHER_TASK_ID"), ContextID: lookup("DRYDOCK_GATEWAY_OTHER_CONTEXT_ID")}
	if !control.valid() {
		return acceptance{}, errors.New("DRYDOCK_GATEWAY_OTHER_TASK_ID and DRYDOCK_GATEWAY_OTHER_CONTEXT_ID must identify the other caller's completed review")
	}
	return acceptance{
		mode: mode, owner: gateway{origin: origin, http: gatewayClient(rt, origin, owner, runID)},
		other: gateway{origin: origin, http: gatewayClient(rt, origin, other, runID)}, control: control,
		interval: 2 * time.Second, messageID: rand.Text(),
	}, nil
}

// gatewayTLSConfig trusts only the PEM certificates in the file DRYDOCK_GATEWAY_CA names, or the system's
// store when it is unset. SSL_CERT_FILE is not how a gateway's CA is named.
func gatewayTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if path := os.Getenv("DRYDOCK_GATEWAY_CA"); path != "" {
		pem, err := os.ReadFile(path) //nolint:gosec // the CA file the runner names
		require.NoError(t, err, "DRYDOCK_GATEWAY_CA must name a readable file")
		config.RootCAs = x509.NewCertPool()
		require.True(t, config.RootCAs.AppendCertsFromPEM(pem), "DRYDOCK_GATEWAY_CA must hold the gateway's CA certificate")
	}
	return config
}

func TestGatewayReviewAcceptance(t *testing.T) {
	mode := os.Getenv("DRYDOCK_GATEWAY_REVIEW")
	if mode == "" {
		t.Skip("set DRYDOCK_GATEWAY_REVIEW to mock or live for an authorized standalone gateway run")
	}
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	runID := "drydock-acceptance-" + hex.EncodeToString(nonce[:])
	transport := &http.Transport{
		ForceAttemptHTTP2:      true,
		TLSClientConfig:        gatewayTLSConfig(t),
		MaxResponseHeaderBytes: 64 << 10,
	}
	t.Cleanup(transport.CloseIdleConnections)
	cfg, err := loadAcceptance(mode, os.Getenv, transport, runID)
	require.NoError(t, err)
	t.Logf("Gateway access-log correlation ID %s", runID)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	ref, err := cfg.verifyReturning(ctx)
	require.NoError(t, err)
	if cfg.hostedMock() {
		// The hosted fixture installs the mock profile, which has the decision model; the in-memory fixtures
		// that call verify do not, so this runs here and not in verifyReturning.
		require.NoError(t, cfg.verifySuggestAgent(ctx))
		if ownerRefPath := os.Getenv("DRYDOCK_GATEWAY_CI_OWNER_REF_PATH"); ownerRefPath != "" {
			require.NoError(t, writeOwnerSeed(ownerRefPath, ownerSeed{taskRef: ref, MessageID: cfg.messageID}))
		}
	}
	if mode == mockMode {
		t.Log("Observed the mock inference marker over A2A and MCP")
	} else {
		t.Log("Validated one synthetic review retrieved over A2A and MCP")
	}
}

func (a acceptance) verifyCardFromChart(ctx context.Context, agent, route, label string) error {
	wantDescription, err := expectedChartDescription(agent)
	if err != nil {
		return fmt.Errorf("%s preflight: %w", label, err)
	}
	if err := a.owner.verifyCard(ctx, agent, route, wantDescription); err != nil {
		return fmt.Errorf("%s preflight: %w", label, err)
	}
	return nil
}

func (a acceptance) verify(ctx context.Context) error {
	_, err := a.verifyReturning(ctx)
	return err
}

func (a acceptance) verifyReturning(ctx context.Context) (taskRef, error) {
	if err := a.verifyCardFromChart(ctx, "review", reviewerRoute, "reviewer"); err != nil {
		return taskRef{}, err
	}
	if a.mode == mockMode {
		if err := a.verifyCardFromChart(ctx, "sample", sampleRoute, "sample"); err != nil {
			return taskRef{}, err
		}
	}
	if a.hostedMock() {
		if err := a.verifyCardFromChart(ctx, "triage", triageRoute, "triage"); err != nil {
			return taskRef{}, err
		}
	}
	if err := a.owner.verifyMCPGet(ctx); err != nil {
		return taskRef{}, fmt.Errorf("MCP transport preflight: %w", err)
	}
	if err := a.preflightOther(ctx); err != nil {
		return taskRef{}, err
	}
	input := message{ID: a.messageID, Role: "ROLE_USER", Parts: []part{{Text: new(prompt)}}}
	ref, err := a.owner.send(ctx, input)
	if err != nil {
		return taskRef{}, fmt.Errorf("single review submission unresolved (check the gateway access-log correlation ID before rerunning): %w", err)
	}
	if ref.ID == a.control.ID || ref.ContextID == a.control.ContextID {
		return taskRef{}, errors.New("the review reused the other caller's task or context")
	}
	a2aResult, err := a.awaitCompleted(ctx, ref)
	if err != nil {
		return taskRef{}, fmt.Errorf("owner A2A retrieval: %w", err)
	}
	if err := requireHidden(ctx, a.other, ref); err != nil {
		return taskRef{}, err
	}
	mcpResult, err := a.owner.readMCP(ctx, ref)
	if err != nil {
		return taskRef{}, fmt.Errorf("owner MCP retrieval: %w", err)
	}
	if err := a.checkOutput(input, a2aResult, mcpResult); err != nil {
		return taskRef{}, err
	}
	if !a.hostedMock() {
		return ref, nil
	}
	if err := a.verifyFinishedIsolation(ctx, ref); err != nil {
		return taskRef{}, err
	}
	if err := a.verifyForeignContinuation(ctx, ref); err != nil {
		return taskRef{}, err
	}
	if err := a.verifyUnscopedTaskListing(ctx, ref); err != nil {
		return taskRef{}, err
	}
	reread, err := a.owner.readA2A(ctx, ref)
	if err != nil {
		return taskRef{}, fmt.Errorf("owner A2A retrieval after the ownership checks: %w", err)
	}
	if err := a.checkOutput(input, reread, mcpResult); err != nil {
		return taskRef{}, err
	}
	return ref, nil
}

func (a acceptance) preflightOther(ctx context.Context) error {
	checkMockArtifact := a.hostedMock()
	for _, p := range []struct {
		name string
		read func(context.Context, taskRef) (reviewTask, error)
	}{{"A2A", a.other.readA2A}, {"MCP", a.other.readMCP}} {
		t, err := p.read(ctx, a.control)
		if err != nil || t.Status.State != completed {
			return fmt.Errorf("other caller did not read its completed control task through %s", p.name)
		}
		if checkMockArtifact {
			text, err := reviewArtifactText(t)
			if err != nil || text != mockReply {
				return fmt.Errorf("other caller did not read the expected mock artifact through %s", p.name)
			}
		}
	}
	if err := requireHidden(ctx, a.owner, a.control); err != nil {
		return fmt.Errorf("effective subject preflight: %w", err)
	}
	return nil
}

func (a acceptance) hostedMock() bool {
	return a.mode == mockMode && hostedFixture(a.owner.origin) && os.Getenv("DRYDOCK_GATEWAY_CI_MOCK") == "true"
}

func requireHidden(ctx context.Context, g gateway, ref taskRef) error {
	if _, err := g.readA2A(ctx, ref); !errors.Is(err, errTaskHidden) {
		return errors.New("A2A did not return the expected cross-subject task denial")
	}
	if _, err := g.readMCP(ctx, ref); !errors.Is(err, errTaskHidden) {
		return errors.New("MCP did not return the expected cross-subject session denial")
	}
	return nil
}

func (a acceptance) awaitCompleted(ctx context.Context, ref taskRef) (reviewTask, error) {
	for {
		t, err := a.owner.readA2A(ctx, ref)
		if err != nil {
			return reviewTask{}, err
		}
		switch t.Status.State {
		case completed:
			return t, nil
		case "TASK_STATE_SUBMITTED", "TASK_STATE_WORKING":
		default:
			return reviewTask{}, errors.New("review task ended without completing")
		}
		select {
		case <-ctx.Done():
			return reviewTask{}, errors.New("review task did not complete within the retrieval deadline")
		case <-time.After(a.interval):
		}
	}
}

func (a acceptance) checkOutput(input message, a2aResult, mcpResult reviewTask) error {
	a2aText, err := reviewText(a2aResult, input)
	if err != nil {
		return fmt.Errorf("A2A artifact: %w", err)
	}
	mcpText, err := reviewText(mcpResult, input)
	if err != nil {
		return fmt.Errorf("MCP artifact: %w", err)
	}
	if a2aText != mcpText {
		return errors.New("A2A and MCP returned different artifact text")
	}
	if a.mode == mockMode {
		if a2aText != mockReply {
			return errors.New("completed task did not return the configured mock model marker")
		}
		return nil
	}
	snapshot := prreview.Snapshot{Base: baseSHA, Head: headSHA, Paths: map[string]int{"add.go": 1}}
	if _, err := snapshot.Validate([]byte(a2aText)); err != nil {
		return errors.New("completed task artifact did not validate against the synthetic review snapshot")
	}
	return nil
}

func reviewText(t reviewTask, input message) (string, error) {
	text, err := reviewArtifactText(t)
	if err != nil {
		return "", err
	}
	users := 0
	for _, msg := range t.History {
		if msg.Role != "ROLE_USER" {
			continue
		}
		users++
		if msg.ID != input.ID || len(msg.Parts) != 1 || !textOnly(msg.Parts[0]) || *msg.Parts[0].Text != *input.Parts[0].Text {
			return "", errors.New("task history did not match the synthetic submission")
		}
	}
	if users != 1 {
		return "", errors.New("task history did not contain exactly one synthetic submission")
	}
	return text, nil
}

func reviewArtifactText(t reviewTask) (string, error) {
	if t.Status.State != completed || len(t.Artifacts) != 1 || len(t.Artifacts[0].Parts) == 0 {
		return "", errors.New("expected a completed task with one nonempty review artifact")
	}
	var text strings.Builder
	for _, p := range t.Artifacts[0].Parts {
		if !textOnly(p) {
			return "", errors.New("review artifact must contain only text parts")
		}
		text.WriteString(*p.Text)
	}
	return text.String(), nil
}

func textOnly(p part) bool {
	return p.Text != nil && len(p.Data) == 0 && len(p.Raw) == 0 && len(p.URL) == 0
}
