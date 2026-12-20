//go:build e2e

package e2e

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type rbacRule struct {
	APIGroups []string `json:"apiGroups"`
	Resources []string `json:"resources"`
	Verbs     []string `json:"verbs"`
}

type rbacRole struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Rules []rbacRule `json:"rules"`
}

type rbacBinding struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	RoleRef struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"roleRef"`
	Subjects []struct {
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"subjects"`
}

// writeVerbs are the verbs that change the cluster; "*" covers them all.
var writeVerbs = []string{"*", "create", "update", "patch", "delete", "deletecollection", "escalate", "bind", "impersonate"}

// wildcardWriteRule returns the rules that let their holder write to every resource of every API group,
// which is cluster-admin in effect (the shape of kagent-tools' default ClusterRole, bound to kagent/kagent-tools).
func wildcardWriteRule(rules []rbacRule) []rbacRule {
	var found []rbacRule
	for _, r := range rules {
		if !slices.Contains(r.APIGroups, "*") || !slices.Contains(r.Resources, "*") {
			continue
		}
		if slices.ContainsFunc(r.Verbs, func(v string) bool { return slices.Contains(writeVerbs, v) }) {
			found = append(found, r)
		}
	}
	return found
}

func TestWildcardWriteRule(t *testing.T) {
	tests := []struct {
		name  string
		rules []rbacRule
		want  int
	}{
		{"kagent-tools default role", []rbacRule{{[]string{"*"}, []string{"*"}, []string{"*"}}}, 1},
		{"wildcard create only", []rbacRule{{[]string{"*"}, []string{"*"}, []string{"get", "create"}}}, 1},
		{"wildcard read only", []rbacRule{{[]string{"*"}, []string{"*"}, []string{"get", "list", "watch"}}}, 0},
		{"named resources with write", []rbacRule{{[]string{""}, []string{"pods"}, []string{"*"}}}, 0},
		{"wildcard group, named resource", []rbacRule{{[]string{"*"}, []string{"secrets"}, []string{"delete"}}}, 0},
		{"kagent-tools read-only role", []rbacRule{
			{[]string{""}, []string{"pods", "services"}, []string{"get", "list", "watch"}},
			{[]string{"apps"}, []string{"deployments"}, []string{"get", "list", "watch"}},
		}, 0},
		{"no rules", nil, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Len(t, wildcardWriteRule(tc.rules), tc.want)
		})
	}
}

// TestKagentServiceAccountsAreNotClusterAdmin checks that no ServiceAccount in kagent is bound, by a
// ClusterRoleBinding or a RoleBinding, to a role that writes to every resource of every API group, and that the
// kagent-tools ServiceAccount does not exist. kagent 1.1.0's chart installs kagent-tools 0.3.2 with exactly
// such a ClusterRole unless install/values/kagent.yaml sets kagent-tools.enabled to false; drydock's agents use
// none of its tools.
func TestKagentServiceAccountsAreNotClusterAdmin(t *testing.T) {
	failDiag(t)

	list := func(t *testing.T, resource string) []json.RawMessage {
		t.Helper()
		var doc struct {
			Items []json.RawMessage `json:"items"`
		}
		require.NoError(t, json.Unmarshal([]byte(kubectl(t, "get", resource, "--all-namespaces", "-o", "json")), &doc))
		return doc.Items
	}

	t.Run("there is no kagent-tools ServiceAccount", func(t *testing.T) {
		assert.Empty(t, kubectl(t, "-n", nsKagent, "get", "serviceaccount/kagent-tools", "--ignore-not-found", "-o", "name"),
			"set kagent-tools.enabled to false in install/values/kagent.yaml")
		assert.Empty(t, kubectl(t, "-n", nsKagent, "get", "remotemcpservers.api.kagent.dev/kagent-tool-server", "--ignore-not-found", "-o", "name"))
	})

	t.Run("no ServiceAccount of kagent is bound to a wildcard write role", func(t *testing.T) {
		roles := map[string]rbacRole{}
		for _, raw := range list(t, "clusterroles.rbac.authorization.k8s.io") {
			var r rbacRole
			require.NoError(t, json.Unmarshal(raw, &r))
			roles["ClusterRole/"+r.Metadata.Name] = r
		}
		for _, raw := range list(t, "roles.rbac.authorization.k8s.io") {
			var r rbacRole
			require.NoError(t, json.Unmarshal(raw, &r))
			roles["Role/"+r.Metadata.Namespace+"/"+r.Metadata.Name] = r
		}
		bindings := append(list(t, "clusterrolebindings.rbac.authorization.k8s.io"), list(t, "rolebindings.rbac.authorization.k8s.io")...)
		require.NotEmpty(t, bindings)
		checked := 0
		for _, raw := range bindings {
			var b rbacBinding
			require.NoError(t, json.Unmarshal(raw, &b))
			for _, s := range b.Subjects {
				if s.Kind != "ServiceAccount" || s.Namespace != nsKagent {
					continue
				}
				key := "ClusterRole/" + b.RoleRef.Name
				if b.RoleRef.Kind == "Role" {
					key = "Role/" + b.Metadata.Namespace + "/" + b.RoleRef.Name
				}
				role, ok := roles[key]
				require.True(t, ok, "binding %s/%s names %s, which does not exist", b.Metadata.Namespace, b.Metadata.Name, key)
				checked++
				assert.Empty(t, wildcardWriteRule(role.Rules),
					"ServiceAccount %s/%s is bound by %s to %s, which writes to every resource", s.Namespace, s.Name, b.Metadata.Name, key)
			}
		}
		assert.Positive(t, checked, "the controller's ServiceAccount is bound to a role, so at least one binding must be checked")
	})
}
