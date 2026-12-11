//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

// TestMain starts one kubectl proxy for the whole run, so tests reach the gateway and the mock
// through the API server without a port-forward per request. It refuses to run at all while a model
// points at a live provider: this suite must never spend money.
func TestMain(m *testing.M) {
	stop, err := startProxy()
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e setup failed (is the stack up? run make up):", err)
		os.Exit(1)
	}
	if err := requireNoLiveModels(); err != nil {
		stop()
		fmt.Fprintln(os.Stderr, "e2e refused to start:", err)
		os.Exit(1)
	}
	code := m.Run()
	stopLocalGateway()
	stop()
	os.Exit(code)
}

// requireNoLiveModels reads the cluster's models and fails if any of them can reach a live API.
func requireNoLiveModels() error {
	root, err := findRoot()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", "-n", nsInference, "get", "agentgatewaymodel", "-o", "json")
	cmd.Dir = root
	cmd.Env = baseEnv(root)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("list the models: %w", err)
	}
	live, err := e2eguard.LiveModelsIn(out)
	if err != nil {
		return err
	}
	if len(live) > 0 {
		return fmt.Errorf("these models point at a live provider (run make profile INFERENCE_PROFILE=mock first): %s",
			strings.Join(live, "; "))
	}
	return nil
}
