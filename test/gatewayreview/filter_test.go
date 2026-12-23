package gatewayreview

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/orchestration"
)

const fixtureControllerHost = "controller.fixture.invalid"

func TestCrossProtocolThroughFilter(t *testing.T) {
	const ownerSubject = "system:serviceaccount:kagent:review-owner"
	const otherSubject = "system:serviceaccount:kagent:review-other"
	for _, tc := range []struct {
		name        string
		hostedMock  bool
		variant     string
		agents      []string
		wantCards   []string
		wantSubmits int
		wantError   string
	}{
		{
			name:        "standalone mock",
			agents:      []string{"review", "sample"},
			wantCards:   []string{"review", "sample"},
			wantSubmits: 1,
		},
		{
			name:        "hosted mock propagates all card descriptions",
			hostedMock:  true,
			agents:      []string{"review", "sample", "triage"},
			wantCards:   []string{"review", "sample", "triage"},
			wantSubmits: 1,
		},
		{
			name:       "hosted mock rejects mismatched triage card description",
			hostedMock: true,
			variant:    "wrong triage card description",
			agents:     []string{"review", "sample", "triage"},
			wantCards:  []string{"review", "sample", "triage"},
			wantError:  "triage preflight: agent card did not report the expected description",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.hostedMock {
				t.Setenv("CI", "true")
				t.Setenv("GITHUB_ACTIONS", "true")
				t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
				t.Setenv("GITHUB_JOB", "e2e")
				t.Setenv("DRYDOCK_GATEWAY_CI_MOCK", "true")
			} else {
				t.Setenv("DRYDOCK_GATEWAY_CI_MOCK", "")
			}
			controller := &fixture{t: t, variant: tc.variant, output: mockReply, controller: true}
			if tc.hostedMock {
				controller.controlA2A = mockReply
				controller.controlMCP = mockReply
			}
			filter, err := orchestration.New(orchestration.Config{
				Hostname: "localhost", PublicPort: 18443, Audience: orchestration.Audience,
				Subjects: []string{ownerSubject, otherSubject}, Agents: tc.agents,
			}, func(_ context.Context, bearer, aud string) (orchestration.Identity, error) {
				assert.Equal(t, orchestration.Audience, aud)
				var identity orchestration.Identity
				switch bearer {
				case fixtureOwner:
					identity.User.Username, identity.User.UID = ownerSubject, "a"
				case fixtureOther:
					identity.User.Username, identity.User.UID = otherSubject, "b"
				default:
					return identity, nil
				}
				identity.Authenticated, identity.Audiences = true, []string{aud}
				return identity, nil
			}, "http://"+fixtureControllerHost, &http.Client{Transport: controller})
			require.NoError(t, err)
			edge := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				assert.Equal(t, fixtureRun, req.Header.Get(runHeader))
				response := httptest.NewRecorder()
				response.Header().Set(edgeHeader, "agentgateway")
				filter.ServeHTTP(response, req)
				return response.Result(), nil
			})
			cfg, err := loadAcceptance(mockMode, fixtureEnv, edge, fixtureRun)
			require.NoError(t, err)
			cfg.interval = 0
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err = cfg.verify(ctx)
			controller.mu.Lock()
			defer controller.mu.Unlock()
			assert.Equal(t, tc.wantCards, controller.cards)
			assert.Equal(t, tc.wantSubmits, controller.submits)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
