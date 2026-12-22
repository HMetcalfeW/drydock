//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A listed private repository (orchestration.privateRepositories). The list needs exactly one caller, and the
// CI fixture admits three, so hack/orchestration-kind.sh writes the list and the one caller into a values file
// of their own, which this test applies for its duration. The repository and the Secret are synthetic: the
// Secret is never created, so the per-request Agent is never Ready and nothing is sent to it or to GitHub.
const (
	privateValuesEnv = "DRYDOCK_E2E_PRIVATE_VALUES"
	privateRepo      = "https://github.com/drydock-e2e/private-fixture"
	privateSecret    = "drydock-e2e-git-read" //nolint:gosec // the name of a Secret, not a credential
)

// listPrivateRepository upgrades the release with the private values file and, when t ends, puts the release's
// own values back.
func listPrivateRepository(t *testing.T, file string) {
	t.Helper()
	before := filepath.Join(t.TempDir(), "before.json")
	require.NoError(t, os.WriteFile(before, []byte(helm(t, "get", "values", release, "-n", nsInference, "-o", "json")), 0o600))
	// --reset-values with the release's own values drops the list: a reused map would keep its key.
	restore := append([]string{"upgrade", release, chartPath(t), "--reset-values", "-f", before}, installFlags()...)
	t.Cleanup(func() {
		if res := run(t, 5*time.Minute, "helm", restore...); res.code != 0 {
			t.Errorf("taking the private repository off the list failed (exit %d):\n%s", res.code, res.combined())
			return
		}
		waitFilterRollout(t)
	})
	helm(t, append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values", "-f", file}, installFlags()...)...)
	waitFilterRollout(t)
}

// privateSpec is thinAgentSpec with one repository entry: url at perRequestSHA, plus extra.
func privateSpec(url string, extra map[string]any) map[string]any {
	spec := thinAgentSpec(false)
	repo := map[string]any{"url": url, "ref": perRequestSHA}
	maps.Copy(repo, extra)
	spec["workspace"] = map[string]any{"repositories": []any{repo}}
	return spec
}

func credentialRef(name, key string) map[string]any {
	return map[string]any{"credentialRef": map[string]any{"name": name, "key": key}}
}

func TestPrivateRepository(t *testing.T) {
	requireWorkspaceFixture(t)
	values := os.Getenv(privateValuesEnv)
	if values == "" && os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Skip("set " + privateValuesEnv + " to a values file that lists the synthetic private repository for one caller")
	}
	require.NotEmpty(t, values, "the CI fixture's private values file is required")
	listPrivateRepository(t, values)

	listed := credentialRef(privateSecret, "authorization")
	// The new policy takes a moment to reach the API server, so the listed pair is asked until it is admitted.
	eventually(t, 2*time.Minute, 2*time.Second, "the policy admits the listed repository with its Secret", func() (bool, string) {
		res := dryRunCreate(t, perRequestCreator, agentManifest(t, perRequestName(t), nil, privateSpec(privateRepo, listed)))
		return res.code == 0, res.combined()
	})

	t.Run("admission", func(t *testing.T) {
		const workspaceMsg = "spec.workspace: at most one repository"
		// Alone: the CRD itself refuses credentialProvider beside credentialRef, so the two never reach the policy.
		provider := map[string]any{"credentialProvider": map[string]any{"name": "git.example", "path": "a"}}
		for _, tc := range []struct {
			name string
			spec map[string]any
		}{
			{"a listed repository without credentialRef", privateSpec(privateRepo, nil)},
			{"a listed repository with another Secret", privateSpec(privateRepo, credentialRef("drydock-e2e-git", "authorization"))},
			{"a listed repository with another key", privateSpec(privateRepo, credentialRef(privateSecret, "token"))},
			// The CRD refuses optional: true itself, so false is what reaches the policy.
			{"a listed repository with optional", privateSpec(privateRepo, map[string]any{
				"credentialRef": map[string]any{"name": privateSecret, "key": "authorization", "optional": false},
			})},
			{"a listed repository with a credentialProvider", privateSpec(privateRepo, provider)},
			{"an unlisted repository with the listed Secret", privateSpec(perRequestRepo, listed)},
			{"a case variant of the listed URL", privateSpec("https://github.com/Drydock-E2E/private-fixture", listed)},
			{"a .git variant of the listed URL", privateSpec(privateRepo+".git", listed)},
		} {
			t.Run(tc.name+" is refused", func(t *testing.T) {
				t.Parallel()
				res := dryRunCreate(t, perRequestCreator, agentManifest(t, perRequestName(t), nil, tc.spec))
				assert.NotEqual(t, 0, res.code, res.combined())
				assert.Contains(t, res.stderr, perRequestDenied)
				assert.Contains(t, res.stderr, workspaceMsg)
			})
		}
	})

	t.Run("through the gateway", func(t *testing.T) {
		c := newGatewayCaller(t)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		const text = "list the files of this repository"
		ws := workspaceOf(privateRepo, workspaceCommit)
		args := map[string]any{"agent": agentArgOf(workspaceAgent), "message": text, "workspace": ws}
		// A filter pod from before the upgrade would ask GitHub about the URL; a prepare creates nothing.
		var receipt workspaceReceipt
		eventually(t, 2*time.Minute, 2*time.Second, "the filter knows the listed repository", func() (bool, string) {
			res, err := c.try(ctx, "prepare_invoke", args)
			if err != nil || res.IsError {
				return false, "prepare_invoke was refused"
			}
			receipt = decodeAs[workspaceReceipt](t, res)
			return receipt.Private, "the receipt is not marked private"
		})
		assert.Equal(t, "unverified", receipt.CommitCheck)
		assert.Equal(t, "not_checked", receipt.SizeCheck)
		assert.Equal(t, ws, receipt.Workspace)
		require.Regexp(t, runAgentName, receipt.RunAgent)

		agentsBefore := runAgentNames(t)
		for _, key := range []string{"credentialRef", "secretName", "token"} {
			beside := map[string]any{"url": privateRepo, "commit": workspaceCommit, key: privateSecret}
			res, err := c.try(ctx, "prepare_invoke", map[string]any{"agent": agentArgOf(workspaceAgent), "message": text, "workspace": beside})
			assert.True(t, err != nil || res.IsError, "a workspace with %s must be refused", key)
			res, err = c.try(ctx, "invoke_agent", withWorkspace(invokeArgs(receipt, text, nil), beside))
			assert.True(t, err != nil || res.IsError, "an invocation with %s must be refused", key)
		}
		branch := map[string]any{"url": privateRepo, "ref": "main"}
		requireRefused(t, c.call(ctx, "prepare_invoke",
			map[string]any{"agent": agentArgOf(workspaceAgent), "message": text, "workspace": branch}), "invalid_argument")
		assert.Equal(t, agentsBefore, runAgentNames(t), "nothing is created by a refused call or a prepare")

		require.False(t, takeRunAgent(t, receipt.RunAgent), "the Agent existed before the invocation")
		res := c.call(ctx, "invoke_agent", invokeArgs(receipt, text, ws))
		require.True(t, res.IsError, "an Agent whose Secret does not exist is never Ready, so nothing is sent")
		assert.Equal(t, "workspace_preparing", errorCode(res))
		spec, ready := readRunAgent(t, receipt.RunAgent)
		assert.False(t, ready)
		want := thinWorkspaceSpec(workspaceAgent, ws)
		want["workspace"] = map[string]any{"repositories": []any{map[string]any{
			"url": privateRepo, "ref": workspaceCommit, "credentialRef": map[string]any{"name": privateSecret, "key": "authorization"},
		}}}
		wantJSON, err := json.Marshal(want)
		require.NoError(t, err)
		gotJSON, err := json.Marshal(spec)
		require.NoError(t, err)
		assert.JSONEq(t, string(wantJSON), string(gotJSON))
	})
}
