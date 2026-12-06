package charts_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Migration parity: the chart must render the same objects that main applies today from
// profiles/inference, install/security and agents. Deleted with those manifests by the switchover.

const subscriptionPlaceholder = "SUBSCRIPTION_IMAGE_REF"

// loadManifests reads every .yaml file under the repo-relative paths (files or directories) into a
// map keyed by object identity. The Namespace is dropped: the chart leaves it to the release.
func loadManifests(t *testing.T, replace map[string]string, paths ...string) map[string]object {
	t.Helper()
	out := map[string]object{}
	for _, rel := range paths {
		root := filepath.Join(repoDir, rel)
		require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || filepath.Ext(path) != ".yaml" {
				return err
			}
			data, readErr := os.ReadFile(path) //nolint:gosec // repo manifests chosen by the test
			require.NoError(t, readErr)
			text := string(data)
			for from, to := range replace {
				text = strings.ReplaceAll(text, from, to)
			}
			for _, d := range parseDocs(t, text) {
				if str(d.obj, "kind") == "Namespace" {
					continue
				}
				id := identity(d.obj)
				require.NotContains(t, out, id, "duplicate %s in %s", id, rel)
				out[id] = d.obj
			}
			return nil
		}))
	}
	return out
}

func goldenObjects(t *testing.T, name string) map[string]object {
	t.Helper()
	out := map[string]object{}
	for _, d := range parseDocs(t, readGolden(t, name)) {
		id := identity(d.obj)
		require.NotContains(t, out, id, "duplicate %s in golden %s", id, name)
		out[id] = d.obj
	}
	return out
}

// diffObjects names every object present on one side only and every pair that differs.
func diffObjects(want, got map[string]object) []string {
	var diffs []string
	for id, w := range want {
		g, ok := got[id]
		switch {
		case !ok:
			diffs = append(diffs, "missing from the chart: "+id)
		case !reflect.DeepEqual(w, g):
			diffs = append(diffs, fmt.Sprintf("differs: %s\n  today: %v\n  chart: %v", id, w, g))
		}
	}
	for id := range got {
		if _, ok := want[id]; !ok {
			diffs = append(diffs, "only in the chart: "+id)
		}
	}
	sort.Strings(diffs)
	return diffs
}

func without(m map[string]object, drop map[string]object) map[string]object {
	out := map[string]object{}
	for id, o := range m {
		if _, ok := drop[id]; !ok {
			out[id] = o
		}
	}
	return out
}

func merge(parts ...map[string]object) map[string]object {
	out := map[string]object{}
	for _, p := range parts {
		for id, o := range p {
			out[id] = o
		}
	}
	return out
}

func TestMigrationParity(t *testing.T) {
	security := []string{"install/security"}
	agents := []string{"agents"}
	tests := []struct {
		name  string
		paths []string
	}{
		{"mock", append(append([]string{"profiles/inference/base", "profiles/inference/mock"}, security...), agents...)},
		{"anthropic", append(append([]string{"profiles/inference/base", "profiles/inference/anthropic"}, security...), agents...)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := loadManifests(t, nil, tt.paths...)
			got := goldenObjects(t, tt.name)
			assert.Empty(t, diffObjects(want, got))
			assert.Len(t, want, len(got))
		})
	}

	// Subscription mode: the objects it adds on top of the mock profile are profiles/subscription
	// with the placeholder replaced by the digest-pinned image, as hack/subscription-image.sh does.
	t.Run("subscription", func(t *testing.T) {
		want := loadManifests(t, map[string]string{subscriptionPlaceholder: testImage}, "profiles/subscription")
		got := without(goldenObjects(t, "mock-subscription"), goldenObjects(t, "mock"))
		assert.Empty(t, diffObjects(want, got))
		assert.Len(t, want, 4)
	})

	t.Run("subscription on anthropic", func(t *testing.T) {
		want := loadManifests(t, map[string]string{subscriptionPlaceholder: testImage}, "profiles/subscription")
		got := without(goldenObjects(t, "anthropic-subscription"), goldenObjects(t, "anthropic"))
		assert.Empty(t, diffObjects(want, got))
	})

	t.Run("the whole subscription render", func(t *testing.T) {
		today := merge(
			loadManifests(t, nil, "profiles/inference/base", "profiles/inference/mock", "install/security", "agents"),
			loadManifests(t, map[string]string{subscriptionPlaceholder: testImage}, "profiles/subscription"),
		)
		assert.Empty(t, diffObjects(today, goldenObjects(t, "mock-subscription")))
	})
}

func TestDiffObjects(t *testing.T) {
	a := object{"kind": "A", "spec": object{"x": "1"}}
	tests := []struct {
		name string
		want map[string]object
		got  map[string]object
		with []string
	}{
		{"equal", map[string]object{"a": a}, map[string]object{"a": a}, nil},
		{"only today", map[string]object{"a": a}, map[string]object{}, []string{"missing from the chart: a"}},
		{"only the chart", map[string]object{}, map[string]object{"a": a}, []string{"only in the chart: a"}},
		{"one field differs", map[string]object{"a": a}, map[string]object{"a": {"kind": "A", "spec": object{"x": "2"}}}, []string{"differs: a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			diffs := diffObjects(tt.want, tt.got)
			require.Len(t, diffs, len(tt.with))
			for i, w := range tt.with {
				assert.Contains(t, diffs[i], w)
			}
		})
	}
}

// TestParityLoaderDropsOnlyTheNamespace guards the one exclusion the parity claim makes.
func TestParityLoaderDropsOnlyTheNamespace(t *testing.T) {
	got := loadManifests(t, nil, "profiles/inference/base")
	require.Len(t, got, 1)
	assert.Contains(t, got, "gateway.networking.k8s.io/v1|Gateway|drydock-inference|inference-gateway")
}
