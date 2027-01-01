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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

// The two cluster-wide policies of charts/drydock/templates/security/admission-cluster.yaml.
const (
	ownerNamesPolicy = "drydock-ownerreference-names"
	gcProxyPolicy    = "drydock-garbage-collector-no-proxy"
)

// observedRefusals counts the responses the tests got that name one of the two cluster-wide policies. A test adds
// to it as the response arrives, so the count holds when the test goes on to fail.
var observedRefusals atomic.Int64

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
// It also fails the run unless the two cluster-wide admission policies refused exactly what the tests
// observed them refuse, so that nothing else in the cluster was refused while the tests ran.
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
	refusedBefore, err := clusterPolicyDenials()
	if err != nil {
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
	if err := verifyClusterPolicyDenials(refusedBefore); err != nil {
		fmt.Fprintln(os.Stderr, "cluster admission policy check failed:", err)
		if code == 0 {
			code = 1
		}
	}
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

// clusterPolicyDenials reads the API server's count of refusals by the two cluster-wide policies.
func clusterPolicyDenials() (float64, error) {
	root, err := findRoot()
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", "get", "--raw", "/metrics")
	cmd.Dir = root
	cmd.Env = baseEnv(root)
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("read the API server's metrics: %w", err)
	}
	return sumClusterDenials(string(out))
}

// sumClusterDenials adds up the two policies' refusals in the API server's metrics. A policy with no series has
// refused nothing. Text without the API server's request counter is not its metrics, so it is an error.
func sumClusterDenials(metrics string) (float64, error) {
	if !strings.Contains(metrics, "# TYPE apiserver_request_total ") {
		return 0, errors.New("the response holds no apiserver_request_total: it is not the API server's metrics")
	}
	var total float64
	for _, policy := range []string{ownerNamesPolicy, gcProxyPolicy} {
		n, _, err := admissionDenials(metrics, policy)
		if err != nil {
			return 0, fmt.Errorf("refusals by %s: %w", policy, err)
		}
		total += n
	}
	return total, nil
}

// verifyClusterPolicyDenials reads the count again and compares it with the one read before the tests.
func verifyClusterPolicyDenials(before float64) error {
	after, err := clusterPolicyDenials()
	if err != nil {
		return err
	}
	observed := observedRefusals.Load()
	fmt.Printf("cluster admission policies: %g refusals before the tests, %g after, %d observed by the tests\n",
		before, after, observed)
	return checkClusterDenials(before, after, observed, os.Getenv("GITHUB_ACTIONS") == "true")
}

// checkClusterDenials requires that the count grew by what the tests observed. On a new cluster, which CI's is,
// it also requires that nothing was refused before the tests started. Shard cluster runs go test twice on one
// cluster (hack/orchestration-kind.sh), and its first run selects no test that observes a refusal, so the second
// run starts at zero too.
func checkClusterDenials(before, after float64, observed int64, newCluster bool) error {
	var errs []error
	if newCluster && before != 0 {
		errs = append(errs, fmt.Errorf("%g requests were refused on this new cluster before the tests started", before))
	}
	if after-before != float64(observed) {
		errs = append(errs, fmt.Errorf("the API server counted %g refusals during the run (%g before, %g after) "+
			"and the tests observed %d: the two must be equal", after-before, before, after, observed))
	}
	return errors.Join(errs...)
}

func TestSumClusterDenials(t *testing.T) {
	const head = "# TYPE apiserver_request_total counter\n"
	series := func(policy, action, value string) string {
		return admissionCheckMetric + `{enforcement_action="` + action + `",error_type="no_error",policy="` + policy +
			`",policy_binding="` + policy + `"} ` + value + "\n"
	}
	for _, tc := range []struct {
		name    string
		text    string
		want    float64
		wantErr bool
	}{
		{"no series is zero", head, 0, false},
		{"sums the deny series of both policies", head + series(ownerNamesPolicy, "deny", "5") +
			series(gcProxyPolicy, "deny", "3") + series(gcProxyPolicy, "audit", "7") +
			series("drydock-per-request-agents", "deny", "11"), 8, false},
		{"a malformed value", head + series(gcProxyPolicy, "deny", "x"), 0, true},
		{"an empty response", "", 0, true},
		{"another server's metrics", "# TYPE other counter\nother 1\n", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sumClusterDenials(tc.text)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.InDelta(t, tc.want, got, 0)
		})
	}
}

func TestCheckClusterDenials(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after float64
		observed      int64
		newCluster    bool
		wantErr       string
	}{
		{"new cluster, nothing refused", 0, 0, 0, true, ""},
		{"new cluster, the probes alone", 0, 8, 8, true, ""},
		{"a long-lived cluster with earlier refusals", 4, 12, 8, false, ""},
		{"a new cluster with an earlier refusal", 1, 9, 8, true, "before the tests started"},
		{"a refusal no test observed", 0, 9, 8, true, "the two must be equal"},
		{"an observed refusal the server did not count", 0, 7, 8, false, "the two must be equal"},
		{"a count that fell", 5, 0, 0, false, "the two must be equal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkClusterDenials(tc.before, tc.after, tc.observed, tc.newCluster)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// refusedOwnerName reports whether drydock-ownerreference-names refuses an owner of this name.
func refusedOwnerName(name string) bool {
	return strings.ContainsAny(name, "/%") || name == "." || name == ".."
}

// ownerColumns prints an object's kind, name and owner names and nothing else of it, so no Secret's data is read
// into the test.
const ownerColumns = "custom-columns=KIND:.kind,NAME:.metadata.name,OWNERS:.metadata.ownerReferences[*].name"

// parseOwnerCensus reads ownerColumns output: the number of objects listed and every owner name they hold.
func parseOwnerCensus(out string) (objects int, owners []string, err error) {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 3 {
			return 0, nil, fmt.Errorf("unexpected census line %q", line)
		}
		objects++
		if fields[2] != "<none>" {
			owners = append(owners, strings.Split(fields[2], ",")...)
		}
	}
	return objects, owners, nil
}

// TestOwnerNameCensus lists the owner names of every stored object in the platform's namespaces:
// drydock-ownerreference-names would refuse none of them, so each can still be updated.
func TestOwnerNameCensus(t *testing.T) {
	failDiag(t)
	var types []string
	for _, r := range strings.Fields(kubectl(t, "api-resources", "--verbs=list", "--namespaced", "-o", "name")) {
		// The metrics API computes its objects and stores none.
		if !strings.HasSuffix(r, ".metrics.k8s.io") {
			types = append(types, r)
		}
	}
	require.NotEmpty(t, types)

	var seen int
	for _, ns := range []string{nsKagent, nsInference, "ate-system", nsAgentgateway, "kube-system"} {
		t.Run(ns, func(t *testing.T) {
			objects, owners, err := parseOwnerCensus(kubectl(t, "-n", ns, "get", strings.Join(types, ","),
				"--no-headers", "-o", ownerColumns))
			require.NoError(t, err)
			require.NotZero(t, objects, "no object listed in %s", ns)
			for _, name := range owners {
				assert.False(t, refusedOwnerName(name), "%s holds an object whose owner name %q the policy refuses", ns, name)
			}
			seen += len(owners)
		})
	}
	assert.NotZero(t, seen, "no object in any namespace has an owner: the census read nothing")
}

func TestRefusedOwnerName(t *testing.T) {
	for name, want := range map[string]bool{
		"sample": false, "drydock.e2e.owner": false, "system:node": false, "...": false,
		"a/b": true, "a%2Fb": true, "a%b": true, ".": true, "..": true,
	} {
		assert.Equal(t, want, refusedOwnerName(name), "name %q", name)
	}
}

func TestParseOwnerCensus(t *testing.T) {
	objects, owners, err := parseOwnerCensus("Pod    a   rs-1\n\nSecret b   <none>\nLease  c   n-1,a/b\n")
	require.NoError(t, err)
	assert.Equal(t, 3, objects)
	assert.Equal(t, []string{"rs-1", "n-1", "a/b"}, owners)

	_, _, err = parseOwnerCensus("Pod a\n")
	assert.ErrorContains(t, err, "unexpected census line")
}
