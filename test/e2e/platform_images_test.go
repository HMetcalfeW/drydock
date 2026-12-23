//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	// localImage matches the two images drydock builds itself and runs in the platform's namespaces. kind
	// loads them, so they have no registry digest: CI tags them ci, make orchestration by their image ID.
	localImage    = regexp.MustCompile(`^drydock/(orchestration-filter|snapshot-store):(ci|dev-[0-9a-f]{12})$`)
	imageByDigest = regexp.MustCompile(`^(.+)@(sha256:[0-9a-f]{64})$`)
)

// TestPlatformImagesArePinned: every container of every pod of kagent, Substrate and agentgateway names its
// image by digest, and by the recorded one where drydock records it.
func TestPlatformImagesArePinned(t *testing.T) {
	failDiag(t)
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "install", "oci-digests.txt"))
	require.NoError(t, err)
	recorded := map[string]string{}
	var mustRun []string // the recorded images, not the charts: each one runs in some pod
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		require.Len(t, fields, 2, "install/oci-digests.txt line %q", line)
		recorded[fields[0]] = fields[1]
		if !strings.Contains(fields[0], "/helm/") && !strings.Contains(fields[0], "/charts/") {
			mustRun = append(mustRun, fields[0])
		}
	}
	require.NotEmpty(t, mustRun)
	versions := readVersionsEnv(t)
	controller := "cr.agentgateway.dev/controller:v" + versions["AGENTGATEWAY_VERSION"]
	recorded[controller] = versions["AGENTGATEWAY_CONTROLLER_DIGEST"]
	recorded["cr.agentgateway.dev/agentgateway:v"+versions["AGENTGATEWAY_VERSION"]] = versions["AGENTGATEWAY_PROXY_DIGEST"]
	mustRun = append(mustRun, controller)

	seen := map[string]bool{}
	for _, ns := range []string{nsKagent, "ate-system", "podcertificate-controller-system", nsAgentgateway} {
		var pods e2ePodList
		require.NoError(t, json.Unmarshal([]byte(kubectl(t, "-n", ns, "get", "pods", "-o", "json")), &pods))
		require.NotEmpty(t, pods.Items, "no pod in %s", ns)
		for _, pod := range pods.Items {
			for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
				where := ns + "/" + pod.Metadata.Name + " container " + c.Name
				if ns == nsKagent && localImage.MatchString(c.Image) {
					continue
				}
				m := imageByDigest.FindStringSubmatch(c.Image)
				if !assert.NotNil(t, m, "%s: image %s names no digest", where, c.Image) {
					continue
				}
				ref, digest := m[1], m[2]
				want, ok := recorded[ref]
				if !ok {
					assert.False(t, strings.HasPrefix(ref, "ghcr.io/kagent-dev/"),
						"%s: %s is a kagent or Substrate image with no line in install/oci-digests.txt", where, ref)
					continue
				}
				assert.Equal(t, want, digest, "%s: %s", where, ref)
				seen[ref] = true
			}
		}
	}
	for _, ref := range mustRun {
		assert.True(t, seen[ref], "no pod runs %s by digest", ref)
	}
}
