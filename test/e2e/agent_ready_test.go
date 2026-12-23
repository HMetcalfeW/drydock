//go:build e2e

package e2e

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

// agentReadyTimeout is how long an Agent has to be Ready after a change.
const agentReadyTimeout = 10 * time.Minute

// readAgent is the Agent as it is now. Take it before a change and hand it to waitAgentReady after the change.
func readAgent(t testing.TB, name string) e2eguard.AgentState {
	t.Helper()
	state, err := agentState(t, name)
	require.NoError(t, err)
	return state
}

// agentState is readAgent for a caller that must go on when the Agent cannot be read.
func agentState(t testing.TB, name string) (e2eguard.AgentState, error) {
	t.Helper()
	get := func(resource, name string) ([]byte, error) {
		res := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", resource+"/"+name, "--ignore-not-found", "-o", "json")
		if res.code != 0 {
			return nil, fmt.Errorf("kubectl get %s/%s failed (exit %d): %s", resource, name, res.code, res.combined())
		}
		return []byte(res.stdout), nil
	}
	agent, err := get("agent.api.kagent.dev", name)
	if err != nil {
		return e2eguard.AgentState{}, err
	}
	return e2eguard.ReadAgentState(agent, get)
}

// waitAgentReady waits until the Agent is Ready on the revision of what it is made of now, not on a Ready that
// is left from before the change (see e2eguard.AgentNotReady). before is readAgent's answer from before it.
func waitAgentReady(t testing.TB, name string, before e2eguard.AgentState) {
	t.Helper()
	require.NoError(t, awaitAgentReady(t, name, before))
}

// awaitAgentReady is waitAgentReady for a caller that must go on when the Agent does not get there.
func awaitAgentReady(t testing.TB, name string, before e2eguard.AgentState) error {
	t.Helper()
	deadline := time.Now().Add(agentReadyTimeout)
	for {
		var why string
		if now, err := agentState(t, name); err != nil {
			why = err.Error()
		} else {
			why = e2eguard.AgentNotReady(before, now)
		}
		if why == "" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("agent %s is not Ready for the change after %s; last: %s", name, agentReadyTimeout, why)
		}
		time.Sleep(2 * time.Second)
	}
}
