//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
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
	stop()
	os.Exit(code)
}

// modelSpec is the part of an AgentgatewayModel the guard reads.
type modelSpec struct {
	Name     string
	Provider string
	BaseURL  string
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
	live, err := liveModelsIn(out)
	if err != nil {
		return err
	}
	if len(live) > 0 {
		return fmt.Errorf("these models point at a live provider (run make profile INFERENCE_PROFILE=mock first): %s",
			strings.Join(live, "; "))
	}
	return nil
}

// liveModelsIn parses `kubectl get agentgatewaymodel -o json` and describes every model that is not
// safe to call from a test. It is an error to find no models at all, since nothing was checked.
func liveModelsIn(data []byte) ([]string, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Provider string `json:"provider"`
				BaseURL  string `json:"baseURL"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("parse the model list: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, errors.New("no AgentgatewayModel in " + nsInference)
	}
	specs := make([]modelSpec, 0, len(list.Items))
	for _, it := range list.Items {
		specs = append(specs, modelSpec{it.Metadata.Name, it.Spec.Provider, it.Spec.BaseURL})
	}
	return liveModels(specs), nil
}

// liveModels returns one description per model that could send a request outside the cluster. Safe
// is: OpenAI-shaped with an in-cluster URL (the mock, or a test's dead backend), or Bedrock with the
// mock's own URL. Anthropic, and anything unrecognised, is refused.
func liveModels(specs []modelSpec) []string {
	var live []string
	for _, s := range specs {
		if reason := liveReason(s); reason != "" {
			live = append(live, s.Name+": "+reason)
		}
	}
	return live
}

func liveReason(s modelSpec) string {
	switch s.Provider {
	case "OpenAI":
		if !inCluster(s.BaseURL) {
			return fmt.Sprintf("provider OpenAI with baseURL %q is not in-cluster", s.BaseURL)
		}
	case "Bedrock":
		if strings.TrimSuffix(s.BaseURL, "/") != mockRoot {
			return fmt.Sprintf("provider Bedrock with baseURL %q is not the mock's", s.BaseURL)
		}
	case "Anthropic":
		return "provider Anthropic calls a live API"
	default:
		return fmt.Sprintf("provider %q is not known to be safe", s.Provider)
	}
	return ""
}

// inCluster reports whether raw is an http URL whose host is a cluster Service name.
func inCluster(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return false
	}
	return strings.HasSuffix(u.Hostname(), ".svc.cluster.local")
}
