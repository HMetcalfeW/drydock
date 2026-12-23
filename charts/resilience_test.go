package charts_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resilienceArgs() []string {
	return []string{"-f", fixture("resilience")}
}

func policies(docs []rendered) []rendered {
	return ofKind(docs, "AgentgatewayPolicy")
}

// requirePolicy asserts the render holds exactly one policy, shaped as the design pins it, and returns
// its spec.traffic. The metadata is compared whole, so a label or an annotation fails here.
func requirePolicy(t *testing.T, docs []rendered, ns string) object {
	t.Helper()
	found := policies(docs)
	require.Len(t, found, 1)
	policy := found[0].obj
	assert.Equal(t, "drydock/templates/inference/policy.yaml", found[0].source)
	assert.Equal(t, "agentgateway.dev/v1alpha1", policy["apiVersion"])
	assert.Equal(t, object{"name": "inference-gateway", "namespace": ns}, policy["metadata"], "no labels, no annotations")
	spec, ok := policy["spec"].(object)
	require.True(t, ok)
	assert.Equal(t, object{
		"targetRefs": []any{object{"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": "inference-gateway"}},
		"traffic":    spec["traffic"],
	}, spec, "one targetRef to the Gateway, no sectionName, nothing but traffic")
	traffic, ok := spec["traffic"].(object)
	require.True(t, ok)
	return traffic
}

func TestResilienceNothingByDefault(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
	}{
		{"defaults", nil},
		{"an empty inference block", []string{"-f", valuesFile(t, "inference: {}")}},
		{"inference set to null", []string{"--set", "inference=null"}},
		{"null on top of the overlay", append(resilienceArgs(), "--set", "inference=null")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			docs := parseDocs(t, renderOK(t, tt.args...))
			assert.Empty(t, policies(docs))
			assert.Len(t, docs, 26, "the object count of the defaults")
		})
	}

	t.Run("an empty block renders the defaults byte for byte", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, renderOK(t), renderOK(t, "-f", valuesFile(t, "inference: {}")))
	})
}

func TestResilienceOverlay(t *testing.T) {
	t.Parallel()
	out := renderOK(t, resilienceArgs()...)
	docs := parseDocs(t, out)
	require.Len(t, docs, 27)
	traffic := requirePolicy(t, docs, releaseNS)
	assert.Equal(t, object{
		"timeouts": object{"request": "2s", "responseIdle": "30s"},
		"retry":    object{"attempts": float64(1), "backoff": "100ms", "codes": []any{float64(429), float64(503), float64(529)}},
	}, traffic)

	baseline := parseDocs(t, renderOK(t))
	var rest []rendered
	for _, d := range docs {
		if str(d.obj, "kind") != "AgentgatewayPolicy" {
			rest = append(rest, d)
		}
	}
	assert.ElementsMatch(t, baseline, rest, "the overlay adds the policy and changes nothing else")
	assert.Equal(t, 1, strings.Count(out, "kind: AgentgatewayPolicy"))
}

func TestResilienceRendering(t *testing.T) {
	if !*update {
		t.Parallel()
	}
	allCodes := "[429, 500, 502, 503, 504, 529]"
	tests := []struct {
		name   string
		values string
		want   object
	}{
		{
			"request only",
			"inference:\n  timeouts:\n    request: 10m",
			object{"timeouts": object{"request": "10m"}},
		},
		{
			"responseIdle only",
			"inference:\n  timeouts:\n    responseIdle: 2m",
			object{"timeouts": object{"responseIdle": "2m"}},
		},
		{
			"retry only with no codes",
			"inference:\n  retry:\n    attempts: 1\n    backoff: 1s\n    codes: []",
			object{"retry": object{"attempts": float64(1), "backoff": "1s", "codes": []any{}}},
		},
		{
			"two attempts and every allowed code",
			"inference:\n  retry:\n    attempts: 2\n    backoff: 500ms\n    codes: " + allCodes,
			object{"retry": object{
				"attempts": float64(2), "backoff": "500ms",
				"codes": []any{float64(429), float64(500), float64(502), float64(503), float64(504), float64(529)},
			}},
		},
		{
			"the largest duration",
			"inference:\n  timeouts:\n    request: 99999m",
			object{"timeouts": object{"request": "99999m"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !*update {
				t.Parallel()
			}
			docs := parseDocs(t, renderOK(t, "-f", valuesFile(t, tt.values)))
			assert.Len(t, docs, 27)
			assert.Equal(t, tt.want, requirePolicy(t, docs, releaseNS))
		})
	}

	t.Run("the policy follows the release namespace", func(t *testing.T) {
		if !*update {
			t.Parallel()
		}
		docs := parseDocs(t, renderOK(t, append(resilienceArgs(), "--namespace", "other")...))
		requirePolicy(t, docs, "other")
	})

	t.Run("values set with --set render the same policy", func(t *testing.T) {
		if !*update {
			t.Parallel()
		}
		docs := parseDocs(t, renderOK(t,
			"--set", "inference.timeouts.request=2s", "--set", "inference.timeouts.responseIdle=30s",
			"--set", "inference.retry.attempts=1", "--set", "inference.retry.backoff=100ms",
			"--set", "inference.retry.codes={429,503,529}"))
		assert.Equal(t, requirePolicy(t, parseDocs(t, renderOK(t, resilienceArgs()...)), releaseNS), requirePolicy(t, docs, releaseNS))
	})

	t.Run("the anthropic profile keeps its models", func(t *testing.T) {
		if !*update {
			t.Parallel()
		}
		docs := parseDocs(t, renderOK(t, append([]string{"-f", overlay("anthropic")}, resilienceArgs()...)...))
		require.Len(t, docs, 26)
		requirePolicy(t, docs, releaseNS)
		golden := parseDocs(t, readGolden(t, "anthropic"))
		for _, name := range allModels {
			assert.Equal(t, named(t, golden, "AgentgatewayModel", name), named(t, docs, "AgentgatewayModel", name), name)
		}
		assert.Len(t, ofKind(docs, "AgentgatewayModel"), len(allModels))
	})
}

// refusedBackoffs are waits outside 1 to 9999 ms, 1 to 60 s and 1m.
var refusedBackoffs = []string{"61s", "99s", "2m", "10m", "10000ms", "99999ms", "1h", "0s", "01s"}

func retryBackoff(backoff string) string {
	return "inference:\n  retry:\n    attempts: 2\n    backoff: " + backoff + "\n    codes: [429]\n"
}

// TestResilienceBackoffBound: the wait before a retry is at most 60 s, with and without the schema. The
// timeouts keep the wider duration rule.
func TestResilienceBackoffBound(t *testing.T) {
	t.Parallel()
	guards := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"schema", nil, "/inference/retry/backoff"},
		{"template alone", []string{"--skip-schema-validation"}, "inference.retry.backoff"},
	}
	for _, guard := range guards {
		for _, backoff := range []string{"1ms", "100ms", "9999ms", "1s", "15s", "59s", "60s", "1m"} {
			t.Run(guard.name+" accepts "+backoff, func(t *testing.T) {
				t.Parallel()
				args := append([]string{"-f", valuesFile(t, retryBackoff(backoff))}, guard.args...)
				traffic := requirePolicy(t, parseDocs(t, renderOK(t, args...)), releaseNS)
				retry, ok := traffic["retry"].(object)
				require.True(t, ok)
				assert.Equal(t, backoff, retry["backoff"])
			})
		}
		for _, backoff := range refusedBackoffs {
			t.Run(guard.name+" refuses "+backoff, func(t *testing.T) {
				t.Parallel()
				res := helmTemplate(t, append([]string{"-f", valuesFile(t, retryBackoff(backoff))}, guard.args...)...)
				assert.NotEqual(t, 0, res.exit, "must be rejected")
				assert.Empty(t, res.stdout, "nothing renders")
				assert.Contains(t, res.stderr, guard.wantErr)
			})
		}
	}
}

// TestResilienceSchemaRejections: the schema stops each rule, and the message names the path.
func TestResilienceSchemaRejections(t *testing.T) {
	t.Parallel()
	retry := func(fields string) string {
		return "inference:\n  retry:\n" + fields
	}
	timeouts := func(fields string) string {
		return "inference:\n  timeouts:\n" + fields
	}
	const goodRetry = "    attempts: 1\n    backoff: 1s\n    codes: [429]\n"
	tests := []struct {
		name    string
		values  string
		wantErr string
	}{
		{"unknown key under inference", "inference:\n  condition: x", "condition"},
		{"inference.enabled", "inference:\n  enabled: true", "enabled"},
		{"inference as a list", "inference: []", "/inference"},
		{"unknown key under timeouts", timeouts("    request: 1s\n    idle: 1s\n"), "idle"},
		{"timeouts.backendRequest", timeouts("    backendRequest: 1s\n"), "backendRequest"},
		{"unknown key under retry", retry(goodRetry + "    jitter: 1\n"), "jitter"},
		{"retry.condition", retry(goodRetry + "    condition: \"true\"\n"), "condition"},
		{"retry.precondition", retry(goodRetry + "    precondition: \"true\"\n"), "precondition"},
		{"empty timeouts", "inference:\n  timeouts: {}", "/inference/timeouts"},
		{"attempts 0", retry("    attempts: 0\n    backoff: 1s\n    codes: [429]\n"), "/inference/retry/attempts"},
		{"attempts 3", retry("    attempts: 3\n    backoff: 1s\n    codes: [429]\n"), "/inference/retry/attempts"},
		{"attempts as a string", retry("    attempts: \"1\"\n    backoff: 1s\n    codes: [429]\n"), "/inference/retry/attempts"},
		{"attempts 1.5", retry("    attempts: 1.5\n    backoff: 1s\n    codes: [429]\n"), "/inference/retry/attempts"},
		{"code 200", retry("    attempts: 1\n    backoff: 1s\n    codes: [200]\n"), "/inference/retry/codes"},
		{"code 400", retry("    attempts: 1\n    backoff: 1s\n    codes: [400]\n"), "/inference/retry/codes"},
		{"code 401", retry("    attempts: 1\n    backoff: 1s\n    codes: [401]\n"), "/inference/retry/codes"},
		{"code 599", retry("    attempts: 1\n    backoff: 1s\n    codes: [599]\n"), "/inference/retry/codes"},
		{"code as a string", retry("    attempts: 1\n    backoff: 1s\n    codes: [\"429\"]\n"), "/inference/retry/codes"},
		{"duplicate codes", retry("    attempts: 1\n    backoff: 1s\n    codes: [429, 429]\n"), "/inference/retry/codes"},
		{"codes not a list", retry("    attempts: 1\n    backoff: 1s\n    codes: 429\n"), "/inference/retry/codes"},
		{"missing attempts", retry("    backoff: 1s\n    codes: [429]\n"), "attempts"},
		{"missing backoff", retry("    attempts: 1\n    codes: [429]\n"), "backoff"},
		{"missing codes", retry("    attempts: 1\n    backoff: 1s\n"), "codes"},
		{"empty retry", "inference:\n  retry: {}", "/inference/retry"},
		{"request 0s", timeouts("    request: 0s\n"), "/inference/timeouts/request"},
		{"request 1h", timeouts("    request: 1h\n"), "/inference/timeouts/request"},
		{"request in words", timeouts("    request: 10 minutes\n"), "/inference/timeouts/request"},
		{"request 1.5s", timeouts("    request: 1.5s\n"), "/inference/timeouts/request"},
		{"request empty", timeouts("    request: \"\"\n"), "/inference/timeouts/request"},
		{"request a number", timeouts("    request: 5\n"), "/inference/timeouts/request"},
		{"request 100000s", timeouts("    request: 100000s\n"), "/inference/timeouts/request"},
		{"request with a leading zero", timeouts("    request: 05s\n"), "/inference/timeouts/request"},
		{"responseIdle 0m", timeouts("    responseIdle: 0m\n"), "/inference/timeouts/responseIdle"},
		{"responseIdle in hours", timeouts("    responseIdle: 2h\n"), "/inference/timeouts/responseIdle"},
		{"backoff 0ms", retry("    attempts: 1\n    backoff: 0ms\n    codes: [429]\n"), "/inference/retry/backoff"},
		{"backoff a number", retry("    attempts: 1\n    backoff: 1\n    codes: [429]\n"), "/inference/retry/backoff"},
		{"backoff in words", retry("    attempts: 1\n    backoff: one second\n    codes: [429]\n"), "/inference/retry/backoff"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, "-f", valuesFile(t, tt.values))
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
		})
	}
}

// TestResilienceTemplateGuards: the limits on billed calls hold when the schema is skipped.
func TestResilienceTemplateGuards(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		values  string
		wantErr string
	}{
		{"attempts 0", "inference:\n  retry:\n    attempts: 0\n    backoff: 1s\n    codes: [429]", "inference.retry.attempts"},
		{"attempts 3", "inference:\n  retry:\n    attempts: 3\n    backoff: 1s\n    codes: [429]", "inference.retry.attempts"},
		{"attempts 255", "inference:\n  retry:\n    attempts: 255\n    backoff: 1s\n    codes: [429]", "inference.retry.attempts"},
		{"attempts a string", "inference:\n  retry:\n    attempts: \"1\"\n    backoff: 1s\n    codes: [429]", "inference.retry.attempts"},
		{"attempts 1.5", "inference:\n  retry:\n    attempts: 1.5\n    backoff: 1s\n    codes: [429]", "inference.retry.attempts"},
		{"code 200", "inference:\n  retry:\n    attempts: 1\n    backoff: 1s\n    codes: [200]", "inference.retry.codes"},
		{"code 599", "inference:\n  retry:\n    attempts: 1\n    backoff: 1s\n    codes: [429, 599]", "inference.retry.codes"},
		{"code as a string", "inference:\n  retry:\n    attempts: 1\n    backoff: 1s\n    codes: [\"429\"]", "inference.retry.codes"},
		{"code 429.5", "inference:\n  retry:\n    attempts: 1\n    backoff: 1s\n    codes: [429.5]", "inference.retry.codes"},
		{"duplicate codes", "inference:\n  retry:\n    attempts: 1\n    backoff: 1s\n    codes: [503, 503, 503]", "inference.retry.codes: 503 is listed more than once"},
		{"codes not a list", "inference:\n  retry:\n    attempts: 1\n    backoff: 1s\n    codes: 429", "inference.retry.codes"},
		{"retry without attempts", "inference:\n  retry:\n    backoff: 1s\n    codes: [429]", "inference.retry.attempts"},
		{"retry without backoff", "inference:\n  retry:\n    attempts: 1\n    codes: [429]", "inference.retry.backoff"},
		{"retry without codes", "inference:\n  retry:\n    attempts: 1\n    backoff: 1s", "inference.retry.codes"},
		{"empty retry", "inference:\n  retry: {}", "inference.retry"},
		{"retry not a map", "inference:\n  retry: 1", "inference.retry"},
		{"backoff 0s", "inference:\n  retry:\n    attempts: 1\n    backoff: 0s\n    codes: [429]", "inference.retry.backoff"},
		{"backoff a number", "inference:\n  retry:\n    attempts: 1\n    backoff: 1\n    codes: [429]", "inference.retry.backoff"},
		{"empty timeouts", "inference:\n  timeouts: {}", "inference.timeouts"},
		{"timeouts with only an unknown key", "inference:\n  timeouts:\n    backendRequest: 1s", "inference.timeouts"},
		{"timeouts not a map", "inference:\n  timeouts: 1s", "inference.timeouts"},
		{"request 1h", "inference:\n  timeouts:\n    request: 1h", "inference.timeouts.request"},
		{"request empty", "inference:\n  timeouts:\n    request: \"\"", "inference.timeouts.request"},
		{"responseIdle in words", "inference:\n  timeouts:\n    responseIdle: 2 minutes", "inference.timeouts.responseIdle"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, "--skip-schema-validation", "-f", valuesFile(t, tt.values))
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
		})
	}

	t.Run("a valid block still renders with the schema skipped", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, append(resilienceArgs(), "--skip-schema-validation")...))
		requirePolicy(t, docs, releaseNS)
	})
	t.Run("an empty block renders nothing with the schema skipped", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, "--skip-schema-validation", "-f", valuesFile(t, "inference: {}")))
		assert.Empty(t, policies(docs))
	})
}
