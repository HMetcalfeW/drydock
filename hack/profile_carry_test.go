package hack_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Helm merges maps, so a carried orchestration.privateRepositories would keep a repository allowed after the
// operator removed it from the deployment file. profile.sh leaves it out of the carry: the files hold the list.

// carryRun runs hack/profile.sh mock against a release that holds the values release, with the deployment file
// deployment, and returns what was carried ("" for no carry file) and the values files of the upgrade.
func carryRun(t *testing.T, release, deployment string) (carry, file string) {
	t.Helper()
	f := keyringProfile(t, "linux", bothKeys())
	f.trusted(t, "helm", `case "$*" in
  "get values "*) printf '%s\n' '`+release+`' ;;
  "install drydock "*) printf '%s\n' '{"chart":{"values":{"providers":{"mock":{"type":"mock"}},"models":{"claude-opus-5-6":{"provider":"mock"}}}},"config":{}}' ;;
  "upgrade --install drydock "*)
    for a in "$@"; do
      case "$a" in */carry.json) cp "$a" "$REC/carry.json" ;; esac
    done ;;
esac
exit 0`)
	file = filepath.Join(f.rec, "deployment.yaml")
	writeFile(t, file, deployment, 0o600)
	res := f.run(t, "profile.sh", []string{"mock"})
	require.Equal(t, 0, res.code, res.stderr)
	data, err := os.ReadFile(filepath.Join(f.rec, "carry.json"))
	if os.IsNotExist(err) {
		return "", file
	}
	require.NoError(t, err)
	return string(data), file
}

// filterRepositories renders the chart with the pinned helm from the carry and then the deployment file, as
// helm upgrade --reset-values merges them, and returns the filter's DRYDOCK_PRIVATE_REPOSITORIES line.
func filterRepositories(t *testing.T, carry, deployment string) (string, bool) {
	t.Helper()
	repo := repoRoot(t)
	helm := filepath.Join(repo, ".bin", "helm")
	if _, err := os.Stat(helm); err != nil {
		failOrSkipPrereq(t, "pinned helm is missing; run make tools")
	}
	dir := t.TempDir()
	carried := filepath.Join(dir, "carry.json")
	writeFile(t, carried, carry, 0o600)
	cmd := exec.CommandContext(t.Context(), helm, "template", "drydock", filepath.Join(repo, "charts", "drydock"), //nolint:gosec // pinned helm, fixed chart
		"--namespace", "drydock-inference", "--show-only", "templates/orchestration/filter.yaml", "-f", carried, "-f", deployment)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "HELM_CACHE_HOME=" + dir, "HELM_CONFIG_HOME=" + dir, "HELM_DATA_HOME=" + dir}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	_, after, found := strings.Cut(string(out), "- name: DRYDOCK_PRIVATE_REPOSITORIES\n")
	if !found {
		return "", false
	}
	line, _, _ := strings.Cut(after, "\n")
	var value string
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(strings.TrimSpace(line), "value: ")), &value))
	return value, true
}

func TestProfileScriptCarryLeavesOutPrivateRepositories(t *testing.T) {
	t.Parallel()
	const gateway = `"enabled":true,"hostname":"localhost","tlsSecretRef":"orchestration-tls","filterImage":"drydock/orchestration-filter:dev",` +
		`"allowedSubjects":["system:serviceaccount:kagent:drydock-orchestrator"],"allowedAgents":["sample"]`
	const two = `"privateRepositories":{"example-org/private-repo":{"secretName":"github-read-example"},` +
		`"example-org/private-other":{"secretName":"github-read-other"}}`
	const release = `{"orchestration":{` + gateway + `,` + two + `,"decisionModel":"jev-1-14"}}`

	for _, tc := range []struct {
		name, deployment, want string
	}{
		{
			name:       "a file that lists one of the release's two repositories leaves one",
			deployment: "orchestration:\n  privateRepositories:\n    example-org/private-repo: {secretName: github-read-example}\n",
			want:       `{"https://github.com/example-org/private-repo":"github-read-example"}`,
		},
		{name: "a file that lists no repository leaves none", deployment: "providers: {}\n"},
		{name: "a file with an empty list leaves none", deployment: "orchestration:\n  privateRepositories: {}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			carry, file := carryRun(t, release, tc.deployment)
			assert.JSONEq(t, `{"orchestration":{`+gateway+`}}`, carry, "everything else of orchestration is still carried")
			value, set := filterRepositories(t, carry, file)
			assert.Equal(t, tc.want != "", set)
			assert.Equal(t, tc.want, value)
		})
	}

	t.Run("a release that holds only the two left out keys carries nothing", func(t *testing.T) {
		t.Parallel()
		carry, _ := carryRun(t, `{"orchestration":{`+two+`,"decisionModel":"jev-1-14"}}`, "providers: {}\n")
		assert.Empty(t, carry)
	})
}
