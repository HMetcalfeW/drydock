//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

var (
	hostKubeconfigPath         string
	hostKubeconfigBefore       string
	hostKubeconfigEnvBaseline  string
	hostKubeconfigFileBaseline string
	envKubeconfigPath          string
	envKubeconfigBefore        string
	envKubeconfigBaseline      string
)

// TestMain starts one kubectl proxy for the whole run, so tests reach the gateway and the mock
// through the API server without a port-forward per request. It refuses to run at all while a model
// points at a live provider or if the host kubeconfig already drifted, and verifies after the run
// (including on setup failure) that the host kubeconfig stayed untouched without echoing its contents.
func TestMain(m *testing.M) {
	if err := captureHostKubeconfigBaseline(); err != nil {
		fmt.Fprintln(os.Stderr, "host kubeconfig check failed:", err)
		os.Exit(1)
	}
	stop, err := startProxy()
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e setup failed (is the stack up? run make up):", err)
		if verifyErr := verifyHostKubeconfigUnchanged(); verifyErr != nil {
			fmt.Fprintln(os.Stderr, "host kubeconfig check failed:", verifyErr)
		}
		os.Exit(1)
	}
	if err := requireNoLiveModels(); err != nil {
		stop()
		fmt.Fprintln(os.Stderr, "e2e refused to start:", err)
		if verifyErr := verifyHostKubeconfigUnchanged(); verifyErr != nil {
			fmt.Fprintln(os.Stderr, "host kubeconfig check failed:", verifyErr)
		}
		os.Exit(1)
	}
	code := m.Run()
	stopLocalGateway()
	stop()
	if err := verifyHostKubeconfigUnchanged(); err != nil {
		fmt.Fprintln(os.Stderr, "host kubeconfig check failed:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// captureHostKubeconfigBaseline snapshots the host kubeconfig (from the password database, ignoring
// $HOME) and any distinct $HOME/.kube/config before tests run, and checks independently against
// DRYDOCK_HOST_KUBECONFIG_BASELINE and any leftover .kube/host-kubeconfig-before file when present.
func captureHostKubeconfigBaseline() error {
	path, err := e2eguard.HostKubeconfigPath()
	if err != nil {
		return err
	}
	digest, err := e2eguard.HostKubeconfigDigest(path)
	if err != nil {
		return err
	}
	hostKubeconfigPath = path
	hostKubeconfigBefore = digest

	envHome := os.Getenv("HOME")
	envHomeDigest := e2eguard.CallerHomeDigest(envHome)
	if envHomeDigest != "" {
		candidate := filepath.Join(strings.TrimRight(envHome, "/"), ".kube", "config")
		if candidate != hostKubeconfigPath {
			envDigest, err := e2eguard.HostKubeconfigDigest(candidate)
			if err != nil {
				return err
			}
			envKubeconfigPath = candidate
			envKubeconfigBefore = envDigest
		}
	}

	if baseline := os.Getenv("DRYDOCK_HOST_KUBECONFIG_BASELINE"); baseline != "" {
		if err := e2eguard.CompareHostKubeconfig(baseline, hostKubeconfigBefore); err != nil {
			return err
		}
		hostKubeconfigEnvBaseline = baseline
	}

	root, err := findRoot()
	if err != nil {
		return err
	}
	baselinePath := filepath.Join(root, ".kube", "host-kubeconfig-before")
	_, statErr := os.Lstat(baselinePath)
	switch {
	case statErr == nil:
		base, err := e2eguard.ParseBaselineFile(baselinePath)
		if err != nil {
			return err
		}
		if err := e2eguard.CompareHostKubeconfig(base.Real, hostKubeconfigBefore); err != nil {
			return err
		}
		hostKubeconfigFileBaseline = base.Real
		if envKubeconfigPath != "" && base.CallerHomeSHA256 != "" && base.CallerHomeSHA256 == envHomeDigest {
			if err := e2eguard.CompareHostKubeconfig(base.Caller, envKubeconfigBefore); err != nil {
				return err
			}
			envKubeconfigBaseline = base.Caller
		}
	case !errors.Is(statErr, os.ErrNotExist):
		return fmt.Errorf("stat host kubeconfig baseline: %w", statErr)
	}
	return nil
}

// verifyHostKubeconfigUnchanged verifies that neither the real host kubeconfig nor any distinct
// $HOME/.kube/config changed and that neither contains the kind-drydock context.
func verifyHostKubeconfigUnchanged() error {
	afterHost, err := e2eguard.HostKubeconfigDigest(hostKubeconfigPath)
	if err != nil {
		return err
	}
	if err := e2eguard.CompareHostKubeconfig(hostKubeconfigBefore, afterHost); err != nil {
		return err
	}
	if hostKubeconfigEnvBaseline != "" {
		if err := e2eguard.CompareHostKubeconfig(hostKubeconfigEnvBaseline, afterHost); err != nil {
			return err
		}
	}
	if hostKubeconfigFileBaseline != "" {
		if err := e2eguard.CompareHostKubeconfig(hostKubeconfigFileBaseline, afterHost); err != nil {
			return err
		}
	}
	if err := e2eguard.CheckNoDrydockContext(hostKubeconfigPath); err != nil {
		return err
	}
	if envKubeconfigPath != "" {
		afterEnv, err := e2eguard.HostKubeconfigDigest(envKubeconfigPath)
		if err != nil {
			return err
		}
		if err := e2eguard.CompareHostKubeconfig(envKubeconfigBefore, afterEnv); err != nil {
			return err
		}
		if envKubeconfigBaseline != "" {
			if err := e2eguard.CompareHostKubeconfig(envKubeconfigBaseline, afterEnv); err != nil {
				return err
			}
		}
		if err := e2eguard.CheckNoDrydockContext(envKubeconfigPath); err != nil {
			return err
		}
	}
	return nil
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
