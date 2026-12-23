package hack_test

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// kagentPlatformSettings checks the three settings of a kagent values document that limit what the platform
// can do. global.watchNamespaces keeps the controller's roles and watch inside `kagent`, so it cannot reach
// Secrets in another namespace. The chart prefers rbac.namespaces when that key is present, and an empty list
// there brings the cluster-wide roles back, so it must be absent, as must the config key that would give the
// watch list a second source. Automatic recovery ends a run whose worker crashed. The UI cannot send the
// bearer token the controller requires, so it is not installed. A missing key means the chart default and fails.
func kagentPlatformSettings(doc string) error {
	var values struct {
		Global struct {
			WatchNamespaces any `json:"watchNamespaces"`
		} `json:"global"`
		RBAC   map[string]any `json:"rbac"`
		Config struct {
			Kubernetes map[string]any `json:"kubernetes"`
			Sessions   struct {
				AutomaticRecovery any `json:"automaticRecovery"`
			} `json:"sessions"`
		} `json:"config"`
		UI struct {
			Enabled any `json:"enabled"`
		} `json:"ui"`
	}
	if err := yaml.Unmarshal([]byte(doc), &values); err != nil {
		return fmt.Errorf("parse values: %w", err)
	}
	watched, ok := values.Global.WatchNamespaces.([]any)
	if !ok || !slices.Equal(watched, []any{"kagent"}) {
		return fmt.Errorf("global.watchNamespaces is %#v, want [kagent]", values.Global.WatchNamespaces)
	}
	if _, ok := values.RBAC["namespaces"]; ok {
		return errors.New("rbac.namespaces is set: it overrides global.watchNamespaces for the roles")
	}
	if _, ok := values.Config.Kubernetes["watchNamespaces"]; ok {
		return errors.New("config.kubernetes.watchNamespaces is set: set only global.watchNamespaces")
	}
	if on, ok := values.Config.Sessions.AutomaticRecovery.(bool); !ok || !on {
		return fmt.Errorf("config.sessions.automaticRecovery is %#v, want true", values.Config.Sessions.AutomaticRecovery)
	}
	if on, ok := values.UI.Enabled.(bool); !ok || on {
		return fmt.Errorf("ui.enabled is %#v, want the boolean false", values.UI.Enabled)
	}
	return nil
}

// TestKagentPlatformSettings guards the values and the committed export, which `hack/drift.sh --update` would
// otherwise regenerate from a weaker setting without any other check failing.
func TestKagentPlatformSettings(t *testing.T) {
	t.Parallel()
	t.Run("the committed files hold the settings", func(t *testing.T) {
		for _, rel := range [][]string{
			{"install", "values", "kagent.yaml"},
			{"install", "kagent-export", "values", "kagent.yaml"},
			{"install", "kagent-export", "values", "kagent-crds.yaml"},
		} {
			t.Run(filepath.Join(rel...), func(t *testing.T) {
				require.NoError(t, kagentPlatformSettings(readRepoFile(t, rel...)))
			})
		}
	})
	t.Run("the check refuses anything else", func(t *testing.T) {
		const (
			global = "global:\n  watchNamespaces: [kagent]\n"
			config = "config:\n  sessions:\n    automaticRecovery: true\n"
			ui     = "ui:\n  enabled: false\n"
		)
		recovery := func(value string) string {
			return "config:\n  sessions:\n    automaticRecovery: " + value + "\n"
		}
		watch := func(value string) string {
			return "global:\n  watchNamespaces: " + value + "\n"
		}
		tests := []struct {
			name, doc, want string
		}{
			{"the three settings pass", global + config + ui, ""},
			{"watch list missing", config + ui, "global.watchNamespaces is <nil>"},
			{"watch list empty", watch("[]") + config + ui, "global.watchNamespaces"},
			{"watch list of one empty name", watch(`[""]`) + config + ui, "global.watchNamespaces"},
			{"watch list with a second namespace", watch("[kagent, default]") + config + ui, "global.watchNamespaces"},
			{"watch list as a string", watch("kagent") + config + ui, "global.watchNamespaces"},
			{"rbac namespaces empty", global + config + ui + "rbac:\n  namespaces: []\n", "rbac.namespaces is set"},
			{"rbac namespaces kagent", global + config + ui + "rbac:\n  namespaces: [kagent]\n", "rbac.namespaces is set"},
			{"watch list under config", global + config + "  kubernetes:\n    watchNamespaces: [kagent]\n" + ui,
				"config.kubernetes.watchNamespaces is set"},
			{"recovery missing", global + "config:\n  sessions:\n    idleTtl: 90000s\n" + ui, "automaticRecovery is <nil>"},
			{"recovery false", global + recovery("false") + ui, "automaticRecovery is false"},
			{"recovery string true", global + recovery(`"true"`) + ui, `automaticRecovery is "true"`},
			{"ui missing", global + config, "ui.enabled is <nil>"},
			{"ui enabled missing", global + config + "ui:\n  resources: {}\n", "ui.enabled is <nil>"},
			{"ui enabled", global + config + "ui:\n  enabled: true\n", "ui.enabled is true"},
			{"ui string false", global + config + "ui:\n  enabled: \"false\"\n", `ui.enabled is "false"`},
			{"invalid yaml", "global: [\n", "parse values"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				err := kagentPlatformSettings(tc.doc)
				if tc.want == "" {
					assert.NoError(t, err)
					return
				}
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want)
			})
		}
	})
}
