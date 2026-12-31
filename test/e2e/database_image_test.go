//go:build e2e

package e2e

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const bundledPostgresDeployment = "deployment/kagent-postgresql"

// imagedContainer is a container's name and the image it runs.
type imagedContainer struct {
	Name  string `json:"name"`
	Image string `json:"image"`
}

// TestBundledPostgresImage checks that kagent's bundled PostgreSQL, which the kagent CLI applies from a
// manifest of its own, runs the image pinned in install/versions.env.
func TestBundledPostgresImage(t *testing.T) {
	failDiag(t)

	want := readVersionsEnv(t)["POSTGRES_IMAGE"]
	require.NotEmpty(t, want, "POSTGRES_IMAGE is missing from install/versions.env")

	// The strategy is Recreate, so an available replica is one of the template read below.
	eventually(t, 2*time.Minute, 2*time.Second, bundledPostgresDeployment+" available", func() (bool, string) {
		res := run(t, time.Minute, "kubectl", "-n", nsKagent, "rollout", "status", bundledPostgresDeployment, "--timeout=30s")
		return res.code == 0, res.combined()
	})

	var deploy struct {
		Spec struct {
			Template struct {
				Spec struct {
					InitContainers []imagedContainer `json:"initContainers"`
					Containers     []imagedContainer `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	require.NoError(t, json.Unmarshal([]byte(kubectl(t, "-n", nsKagent, "get", bundledPostgresDeployment, "-o", "json")), &deploy))

	spec := deploy.Spec.Template.Spec
	got := map[string]string{}
	for _, c := range append(spec.InitContainers, spec.Containers...) {
		got[c.Name] = c.Image
	}
	// Every container of the workload runs the PostgreSQL image: the server and the sidecar that reloads its
	// certificates.
	assert.Equal(t, map[string]string{"tls-reloader": want, "postgresql": want}, got,
		"each container must run the tag and digest pinned in install/versions.env")
}
