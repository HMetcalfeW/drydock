package charts_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The limits of the two gateway proxy pods: gateways.<gateway>.<key>, rendered into the gateway's
// AgentgatewayParameters as spec.resources.

var gatewayParameters = map[string]string{"inference": "inference-gateway", "orchestration": "orchestration"}

var gatewayLimitKeys = []struct {
	key, resource, def, low, high, below, above string
}{
	{"memoryLimitMiB", "memory", "1024", "128", "16384", "127", "16385"},
	{"ephemeralStorageLimitMiB", "ephemeral-storage", "256", "64", "4096", "63", "4097"},
}

// wantGatewayResources is spec.resources at the chart's defaults. The requests are fixed, and there is no
// CPU limit.
func wantGatewayResources() object {
	return object{
		"limits":   object{"memory": "1024Mi", "ephemeral-storage": "256Mi"},
		"requests": object{"cpu": "100m", "memory": "128Mi", "ephemeral-storage": "64Mi"},
	}
}

func gatewayResources(t *testing.T, args ...string) map[string]any {
	t.Helper()
	docs := parseDocs(t, renderOK(t, append(orchestrationArgs(), args...)...))
	out := map[string]any{}
	for gateway, name := range gatewayParameters {
		out[gateway] = at(t, named(t, docs, "AgentgatewayParameters", name), "spec", "resources")
	}
	return out
}

func TestGatewayLimits(t *testing.T) {
	t.Parallel()

	t.Run("the defaults", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, map[string]any{"inference": wantGatewayResources(), "orchestration": wantGatewayResources()},
			gatewayResources(t))
	})

	for gateway := range gatewayParameters {
		for _, k := range gatewayLimitKeys {
			path := "gateways." + gateway + "." + k.key
			for _, value := range []string{k.low, k.high} {
				t.Run(path+" "+value+" changes that gateway only", func(t *testing.T) {
					t.Parallel()
					want := map[string]any{"inference": wantGatewayResources(), "orchestration": wantGatewayResources()}
					limits, ok := at(t, want[gateway], "limits").(object)
					require.True(t, ok)
					limits[k.resource] = value + "Mi"
					assert.Equal(t, want, gatewayResources(t, "--set-json", path+"="+value))
				})
			}
		}
	}
}

// refusedBySchema renders with args and requires that nothing renders and the error holds each of want.
func refusedBySchema(t *testing.T, args []string, want ...string) {
	t.Helper()
	res := helmTemplate(t, args...)
	assert.NotZero(t, res.exit)
	assert.Empty(t, res.stdout)
	for _, w := range want {
		assert.Contains(t, res.stderr, w)
	}
}

func TestGatewayLimitsRefused(t *testing.T) {
	t.Parallel()
	for gateway := range gatewayParameters {
		for _, k := range gatewayLimitKeys {
			path := "gateways." + gateway + "." + k.key
			for _, bad := range []struct{ name, value string }{
				{"below the range", k.below},
				{"above the range", k.above},
				{"a string", `"` + k.def + `"`},
				{"a float", k.def + ".5"},
			} {
				t.Run(path+" "+bad.name, func(t *testing.T) {
					t.Parallel()
					refusedBySchema(t, []string{"--set-json", path + "=" + bad.value}, "gateways/"+gateway+"/"+k.key)
				})
			}
		}
	}

	for _, tc := range []struct {
		name, values string
		want         []string
	}{
		{"gateways is null", "gateways: null", []string{"gateways"}},
		{"gateways.inference is missing", "gateways:\n  inference: null", []string{"/gateways", "inference"}},
		{"gateways.orchestration is missing", "gateways:\n  orchestration: null", []string{"/gateways", "orchestration"}},
		{"inference memory is missing", "gateways:\n  inference:\n    memoryLimitMiB: null", []string{"/gateways/inference", "memoryLimitMiB"}},
		{"inference storage is missing", "gateways:\n  inference:\n    ephemeralStorageLimitMiB: null", []string{"/gateways/inference", "ephemeralStorageLimitMiB"}},
		{"orchestration memory is missing", "gateways:\n  orchestration:\n    memoryLimitMiB: null", []string{"/gateways/orchestration", "memoryLimitMiB"}},
		{"orchestration storage is missing", "gateways:\n  orchestration:\n    ephemeralStorageLimitMiB: null", []string{"/gateways/orchestration", "ephemeralStorageLimitMiB"}},
		{"unknown key under gateways", "gateways:\n  other: {}", []string{"/gateways", "other"}},
		{"unknown key under inference", "gateways:\n  inference:\n    cpuLimit: 1", []string{"/gateways/inference", "cpuLimit"}},
		{"unknown key under orchestration", "gateways:\n  orchestration:\n    cpuLimit: 1", []string{"/gateways/orchestration", "cpuLimit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			refusedBySchema(t, []string{"-f", valuesFile(t, tc.values)}, tc.want...)
		})
	}
}
