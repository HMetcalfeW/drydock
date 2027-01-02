//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/snapshot"
)

// A local folder's run and the store it goes through, on the mock profile in the CI orchestration fixture,
// which installs the store. The admission rule of a snapshot's URL is TestSnapshotAgentAdmission's, and what a
// sandbox shell reaches of the store is TestSandboxNetworkFromInside's.
const (
	storeName        = "drydock-snapshots"
	storeDeployment  = "deployment/" + storeName
	storeSelector    = "app.kubernetes.io/name=" + storeName
	storeHost        = storeName + ".kagent.svc"
	snapshotBase     = "https://" + storeHost + "/"
	uploadPath       = "/snapshots"
	uploadType       = "application/x-git-packed-objects"
	storeDNSLine     = "rewrite name exact " + storeHost + " " + storeHost + ".cluster.local"
	storeHTTPSPort   = 8443
	storeWritePort   = 8080
	storeServicePort = 443
)

// requireSnapshotStore skips where the release has no snapshot store. CI's fixture installs one, so there the
// absence is a failure.
func requireSnapshotStore(t *testing.T) {
	t.Helper()
	if strings.TrimSpace(kubectl(t, "-n", nsKagent, "get", storeDeployment, "--ignore-not-found", "-o", "name")) == "" {
		if os.Getenv("GITHUB_ACTIONS") != "true" {
			t.Skip("the release has no snapshot store: orchestration.snapshotImage is empty")
		}
		require.FailNow(t, "CI's fixture sets orchestration.snapshotImage, and the release has no "+storeDeployment)
	}
	failDiag(t)
	kubectl(t, "-n", nsKagent, "rollout", "status", storeDeployment, "--timeout=100s")
}

// folderFixture is a folder made for one run. marker is in each of its files, so no two runs share a commit.
type folderFixture struct {
	path, marker string
}

func snapshotFolder(t *testing.T) folderFixture {
	t.Helper()
	f := folderFixture{path: filepath.Join(t.TempDir(), "folder"), marker: randHex(t, 4)}
	for name, file := range map[string]struct {
		content string
		mode    os.FileMode
	}{
		".gitignore":  {"*.log\n", 0o644},
		"README.md":   {f.readme(), 0o644},
		"bin/run.sh":  {f.script(), 0o755},
		"src/app.txt": {f.app(), 0o644},
		"ignored.log": {"left out " + f.marker + "\n", 0o644},
	} {
		full := filepath.Join(f.path, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o750))
		require.NoError(t, os.WriteFile(full, []byte(file.content), file.mode))
		require.NoError(t, os.Chmod(full, file.mode)) // whatever the umask
	}
	require.NoError(t, os.Symlink("src/app.txt", filepath.Join(f.path, "link")))
	return f
}

func (f folderFixture) readme() string { return "readme-" + f.marker + "\n" }
func (f folderFixture) script() string { return "#!/bin/sh\necho script-" + f.marker + "\n" }
func (f folderFixture) app() string    { return "app-" + f.marker + "\n" }

// takeSnapshot packs folder as drydock-snapshot's preview and --send each do.
func takeSnapshot(t *testing.T, folder string) *snapshot.Snapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	s, err := snapshot.Take(ctx, folder, snapshot.Options{MaxMiB: snapshot.DefaultMaxMiB})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, s.Close()) })
	require.Empty(t, s.Hits, "the fixture holds no secret\n%s", s.Summary())
	return s
}

// sendSnapshot uploads s with the client package drydock-snapshot uses, as the gateway's owner, and returns
// the workspace it prints.
func sendSnapshot(t *testing.T, s *snapshot.Snapshot) workspaceArg {
	t.Helper()
	_, ca, err := gatewayOriginAndCA()
	require.NoError(t, err)
	env := map[string]string{"DRYDOCK_GATEWAY_URL": orchestrationOrigin(t), "DRYDOCK_GATEWAY_CA": ca}
	// The bearer is in the client's standard input only; no message prints it.
	gateway, err := snapshot.NewGateway(func(k string) string { return env[k] },
		bytes.NewReader(mustJSON(t, orchestratorHeaders(t))))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), callBudget)
	defer cancel()
	line, err := gateway.Send(ctx, s)
	require.NoError(t, err, "the upload through the gateway")
	body, ok := strings.CutPrefix(line, "workspace ")
	require.True(t, ok, "the client's line: %q", line)
	var ws workspaceArg
	require.NoError(t, json.Unmarshal([]byte(body), &ws), "the client's line: %q", line)
	require.Equal(t, s.Commit, ws.Commit, "the workspace is at the snapshot's commit")
	return ws
}

// storeUploads is the store's log line of every upload that reached it, held or refused.
func storeUploads(t *testing.T) []string {
	t.Helper()
	var lines []string
	for _, line := range strings.Split(kubectl(t, "-n", nsKagent, "logs", storeDeployment), "\n") {
		if strings.Contains(line, "snapshot held") || strings.Contains(line, "snapshot refused") {
			lines = append(lines, line)
		}
	}
	return lines
}

// listedEntries reads list_files' answer: a file's or a link's size under its name, and no size under a
// directory's name, which ends in a slash. .git, the checkout's own directory, is left out.
func listedEntries(result string) map[string]string {
	entries := map[string]string{}
	for _, line := range strings.Split(result, "\n") {
		name, size, _ := strings.Cut(strings.TrimSpace(line), "\t")
		if name != "" && name != ".git/" {
			entries[name] = size
		}
	}
	return entries
}

// TestLocalFolderWorkspace takes one folder the whole way: packed by the client package, uploaded through the
// gateway, prepared, invoked and read by the run's file tools. The same upload is the one another caller then
// tries to name, and an upload without an allowed bearer is shown not to reach the store.
func TestLocalFolderWorkspace(t *testing.T) {
	requireWorkspaceFixture(t)
	requireSnapshotStore(t)

	folder := snapshotFolder(t)
	preview := takeSnapshot(t, folder.path)
	require.Contains(t, preview.Summary(), "left out by .gitignore: 1", "control: the preview leaves a file out")
	require.True(t, strings.HasSuffix(preview.Summary(), "\ncommit "+preview.Commit+"\n"),
		"the preview ends with its commit\n%s", preview.Summary())
	// --send packs the folder again.
	sent := takeSnapshot(t, folder.path)
	require.Equal(t, preview.Commit, sent.Commit, "the preview's commit is the one that is sent")

	owner := newGatewayCaller(t)

	// No t.Parallel: the store's log is counted before and after.
	t.Run("an upload without an allowed bearer does not reach the store", func(t *testing.T) {
		defer owner.as(t)()
		before := len(storeUploads(t))
		const body = "not a pack"
		ctx, cancel := context.WithTimeout(t.Context(), callBudget)
		defer cancel()
		post := func(t *testing.T, headers map[string]string) (mcpStatus, uploadStatus int) {
			t.Helper()
			client := gatewayMCPClient(t, headers)
			return gatewayRequest(ctx, t, client, http.MethodPost, "/mcp", mcpHeaders, mcpInitialize).status,
				gatewayRequest(ctx, t, client, http.MethodPost, uploadPath, map[string]string{"Content-Type": uploadType}, body).status
		}
		for _, tc := range []struct {
			name    string
			headers map[string]string
			want    int
		}{
			{"no bearer", nil, http.StatusUnauthorized},
			{"a bearer the cluster did not issue", map[string]string{"Authorization": "Bearer drydock-e2e-no-token"}, http.StatusUnauthorized},
			{"a subject that is not allowed", map[string]string{"Authorization": "Bearer " + mintScopedToken(t, "default", "10m")}, http.StatusForbidden},
		} {
			mcpStatus, uploadStatus := post(t, tc.headers)
			assert.Equal(t, tc.want, mcpStatus, "%s: /mcp", tc.name)
			assert.Equal(t, mcpStatus, uploadStatus, "%s: %s answers as /mcp does", tc.name, uploadPath)
		}

		// Control: the same body with an allowed bearer reaches the store, which refuses it and logs that.
		reply := gatewayRequest(ctx, t, owner.httpClient(), http.MethodPost, uploadPath,
			map[string]string{"Content-Type": uploadType}, body)
		require.Equal(t, http.StatusUnprocessableEntity, reply.status, "control: the store answers: %s", reply.body)
		require.Contains(t, reply.body, "not_a_pack")
		var lines []string
		eventually(t, time.Minute, time.Second, "the store logs the control's upload", func() (bool, string) {
			lines = storeUploads(t)
			return len(lines) > before, strings.Join(lines, "\n")
		})
		require.Len(t, lines, before+1, "only the control reached the store:\n%s", strings.Join(lines, "\n"))
		assert.Contains(t, lines[before], "not_a_pack")
	})

	ws := sendSnapshot(t, sent)

	t.Run("another caller is told the snapshot is not there", func(t *testing.T) {
		other := &gatewayCaller{
			t: t, url: orchestrationOrigin(t) + "/mcp", minted: time.Now(),
			client: gatewayMCPClient(t, map[string]string{"Authorization": "Bearer " + mintScopedToken(t, "drydock-e2e-other", "10m")}),
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*callBudget)
		defer cancel()
		// Control: this caller may prepare. A receipt without a workspace also gives its fingerprint.
		fingerprint := other.prepare(ctx, "say hello", nil).PrincipalFingerprint
		require.NotEmpty(t, fingerprint)
		require.NotContains(t, ws.URL, fingerprint, "the two callers have their own fingerprints")
		for name, named := range map[string]*workspaceArg{
			"the uploader's URL":                              &ws,
			"the uploader's commit under its own fingerprint": workspaceOf(snapshotBase+fingerprint+"/"+ws.Commit, ws.Commit),
		} {
			res := other.call(ctx, "prepare_invoke", map[string]any{
				"agent": agentArgOf(workspaceAgent), "message": "say hello", "workspace": named,
			})
			requireRefused(t, res, "workspace_not_found")
			assert.Contains(t, toolText(res), "holds no snapshot of yours", name)
		}
	})

	t.Run("the run's sandbox holds exactly the folder's files", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), callBudget)
		defer cancel()
		defer owner.as(t)()
		receipt := owner.prepare(ctx, "say hello", &ws)
		assert.Equal(t, snapshotBase+receipt.PrincipalFingerprint+"/"+sent.Commit, ws.URL, "the URL is under the caller's own fingerprint")
		assert.Equal(t, &ws, receipt.Workspace)
		assert.True(t, receipt.Local, "the receipt says that the workspace is a folder's snapshot")
		require.NotNil(t, receipt.Files)
		require.NotNil(t, receipt.Bytes)
		assert.EqualValues(t, 5, *receipt.Files, ".gitignore, README.md, bin/run.sh, link and src/app.txt")
		assert.EqualValues(t, 5*4096, *receipt.Bytes, "a block each")
		assert.Equal(t, "verified", receipt.CommitCheck)
		assert.Equal(t, "within_limit", receipt.SizeCheck)
		assert.Equal(t, "mock", receipt.Provider)
		takeRunAgent(t, receipt.RunAgent)
		h := &hostileRun{c: owner, ws: &ws, agent: receipt.RunAgent}

		const (
			atRoot = iota
			atBin
			atSrc
			atHead
			atReadme
			atScript
			atApp
			atLink
			atGitignore
			atIgnored
		)
		got := h.results(t, hostileScript{steps: []mockScriptStep{
			atRoot:      listStep("."),
			atBin:       listStep("bin"),
			atSrc:       listStep("src"),
			atHead:      readStep(".git/HEAD"),
			atReadme:    readStep("README.md"),
			atScript:    readStep("bin/run.sh"),
			atApp:       readStep("src/app.txt"),
			atLink:      readStep("link"),
			atGitignore: readStep(".gitignore"),
			atIgnored:   readStep("ignored.log"),
		}})
		// A link's size is that of the file it resolves to.
		size := func(content string) string { return strconv.Itoa(len(content)) }
		assert.Equal(t, map[string]string{
			".gitignore": size("*.log\n"), "README.md": size(folder.readme()), "link": size(folder.app()), "bin/": "", "src/": "",
		}, listedEntries(got[atRoot]), "the checkout's top:\n%s", got[atRoot])
		assert.Equal(t, map[string]string{"run.sh": size(folder.script())}, listedEntries(got[atBin]), "bin:\n%s", got[atBin])
		assert.Equal(t, map[string]string{"app.txt": size(folder.app())}, listedEntries(got[atSrc]), "src:\n%s", got[atSrc])
		// The commit fixes every name, content and mode, the executable bit and the link among them.
		assert.Contains(t, got[atHead], sent.Commit, "the checkout is at the commit that was sent")
		for step, want := range map[int]string{
			atReadme: folder.readme(), atScript: "echo script-" + folder.marker,
			atApp: folder.app(), atLink: folder.app(), atGitignore: "*.log",
		} {
			assert.Contains(t, got[step], strings.TrimSpace(want), "step %d read:\n%s", step, got[step])
		}
		assert.Contains(t, got[atIgnored], "no such file or directory", "the file .gitignore leaves out is not there")
	})
}

// storePodView is what TestSnapshotStorePod reads of the store's pod.
type storePodView struct {
	Metadata struct {
		Name              string `json:"name"`
		DeletionTimestamp string `json:"deletionTimestamp"`
	} `json:"metadata"`
	Spec struct {
		AutomountServiceAccountToken *bool `json:"automountServiceAccountToken"`
		ShareProcessNamespace        *bool `json:"shareProcessNamespace"`
		SecurityContext              struct {
			RunAsNonRoot   *bool  `json:"runAsNonRoot"`
			RunAsUser      *int64 `json:"runAsUser"`
			SeccompProfile struct {
				Type string `json:"type"`
			} `json:"seccompProfile"`
		} `json:"securityContext"`
		Containers []struct {
			SecurityContext struct {
				ReadOnlyRootFilesystem   *bool `json:"readOnlyRootFilesystem"`
				AllowPrivilegeEscalation *bool `json:"allowPrivilegeEscalation"`
				Privileged               *bool `json:"privileged"`
				Capabilities             struct {
					Add  []string `json:"add"`
					Drop []string `json:"drop"`
				} `json:"capabilities"`
			} `json:"securityContext"`
			Resources struct {
				Limits map[string]string `json:"limits"`
			} `json:"resources"`
		} `json:"containers"`
		Volumes []map[string]json.RawMessage `json:"volumes"`
	} `json:"spec"`
	Status struct {
		PodIP string `json:"podIP"`
	} `json:"status"`
}

func storePod(t *testing.T) storePodView {
	t.Helper()
	var list struct {
		Items []storePodView `json:"items"`
	}
	require.NoError(t, json.Unmarshal([]byte(kubectl(t, "-n", nsKagent, "get", "pods", "-l", storeSelector, "-o", "json")), &list))
	live := slices.DeleteFunc(list.Items, func(p storePodView) bool { return p.Metadata.DeletionTimestamp != "" })
	require.Len(t, live, 1, "the store has one pod")
	return live[0]
}

// runInStorePod runs a bash script in a container of its own beside the store, whose image has no shell, and
// returns what it printed. The container has the pod's network and, as the pod shares one, its process
// namespace, and it runs as the store's uid and gid.
func runInStorePod(t *testing.T, pod, image, script string, args ...string) string {
	t.Helper()
	code, logs := runEphemeral(t, nsKagent, pod, image, "store", append([]string{"bash", "-c", script, "_"}, args...)...)
	require.Zero(t, logs.code, "read what the script beside the store printed\n%s", logs.combined())
	require.Zero(t, code, "the script beside the store failed\n%s", logs.stdout)
	return logs.stdout
}

// storeProbeScript reads the store through its process in /proc, which gives the file system and the mounts
// that the store itself sees, not those of the container the script runs in. "$1" names the file of each write.
// The token is looked for in the mount table too, which no symlink leads out of; the snapshots volume's line
// shows that the table was read.
const storeProbeScript = `store=
for p in /proc/[0-9]*; do
  if [ "$(readlink "$p/exe" 2>/dev/null)" = /snapshot-store ]; then store=$p; fi
done
if [ -z "$store" ]; then echo "no process runs /snapshot-store"; exit 1; fi
ls "$store/root/" >/dev/null || exit 1
for d in / /usr/bin /tmp /var/tmp /var/lib/drydock-snapshots; do
  dir="$store/root$d"
  if [ ! -d "$dir" ]; then echo "absent $d"
  elif e=$(touch "$dir/$1" 2>&1); then rm "$dir/$1" && echo "wrote $d"
  else echo "refused $d: $e"
  fi
done
mounts=$(cat "$store/mountinfo") || exit 1
case $mounts in
*secrets/kubernetes.io/serviceaccount*) echo "token mounted" ;;
*" /var/lib/drydock-snapshots "*)
  if [ -e "$store/root/var/run/secrets/kubernetes.io/serviceaccount" ]; then echo "token mounted"; else echo "no token"; fi ;;
*) echo "the mount table has no snapshots volume"; exit 1 ;;
esac
grep '^Uid:' "$store/status"`

// TestSnapshotStorePod reads the running pod and, on the store's own file system, tries what it must not do.
func TestSnapshotStorePod(t *testing.T) {
	requireSnapshotStore(t)
	pod := storePod(t)
	yes, no, user := true, false, int64(65532)

	assert.Equal(t, &no, pod.Spec.AutomountServiceAccountToken)
	assert.Equal(t, &yes, pod.Spec.ShareProcessNamespace)
	assert.Equal(t, &yes, pod.Spec.SecurityContext.RunAsNonRoot)
	assert.Equal(t, &user, pod.Spec.SecurityContext.RunAsUser)
	assert.Equal(t, "RuntimeDefault", pod.Spec.SecurityContext.SeccompProfile.Type)
	require.Len(t, pod.Spec.Containers, 1)
	c := pod.Spec.Containers[0]
	assert.Equal(t, &yes, c.SecurityContext.ReadOnlyRootFilesystem)
	assert.Equal(t, &no, c.SecurityContext.AllowPrivilegeEscalation)
	assert.NotEqual(t, &yes, c.SecurityContext.Privileged)
	assert.Equal(t, []string{"ALL"}, c.SecurityContext.Capabilities.Drop)
	assert.Empty(t, c.SecurityContext.Capabilities.Add)
	assert.NotEmpty(t, c.Resources.Limits["memory"])
	volumes := map[string]string{}
	for _, v := range pod.Spec.Volumes {
		var name string
		require.NoError(t, json.Unmarshal(v["name"], &name))
		volumes[name] = string(mustJSON(t, v))
	}
	require.Len(t, volumes, 2, "no volume but the snapshots and the certificate: %v", volumes)
	assert.Contains(t, volumes["snapshots"], `"emptyDir":{`)
	assert.Contains(t, volumes["snapshots"], `"sizeLimit":`)
	assert.Contains(t, volumes["tls"], `"podCertificate":`)
	assert.NotContains(t, volumes["tls"], "serviceAccountToken")

	out := runInStorePod(t, pod.Metadata.Name, databaseImage(t), storeProbeScript, ".drydock-e2e-"+randHex(t, 4))
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 7, "the probe's output:\n%s", out)
	// A writable root would answer "Permission denied" in these, which root owns; only a read-only one answers so.
	readOnly := func(line, dir string) bool {
		return strings.HasPrefix(line, "refused "+dir+": ") && strings.Contains(line, "Read-only file system")
	}
	for i, dir := range []string{"/", "/usr/bin"} {
		assert.True(t, readOnly(lines[i], dir), "%s is on the read-only root:\n%s", dir, out)
	}
	// The image need not have a temporary directory; one that it has is on that root too.
	for i, dir := range []string{"/tmp", "/var/tmp"} {
		assert.True(t, readOnly(lines[2+i], dir) || lines[2+i] == "absent "+dir, "%s takes no write:\n%s", dir, out)
	}
	assert.Equal(t, "wrote /var/lib/drydock-snapshots", lines[4], "control: the emptyDir takes a write\n%s", out)
	assert.Equal(t, "no token", lines[5], out)
	assert.Equal(t, []string{"Uid:", "65532", "65532", "65532", "65532"}, strings.Fields(lines[6]),
		"the store process's real, effective, saved and file system uid:\n%s", out)
}

// TestSnapshotStoreNetwork connects to the store's two ports from pods that must not reach them. A pod with
// the filter's label is the control of the write port, and the store's own loopback shows that both ports
// listen. No probe can pose as the Substrate egress gateway (see TestDecisionsListenerAdmitsOnlyTheFilter);
// TestLocalFolderWorkspace's run is cloned through it from the read port.
func TestSnapshotStoreNetwork(t *testing.T) {
	requireSnapshotStore(t)
	// The kagent chart's own PostgreSQL image has bash; reusing it needs no extra pull.
	image := jsonValue(t, nsKagent, "deploy/kagent-postgresql", "{.spec.template.spec.containers[0].image}")
	apiIP := jsonValue(t, "default", "svc/kubernetes", "{.spec.clusterIP}")
	serviceIP := jsonValue(t, nsKagent, "svc/"+storeName, "{.spec.clusterIP}")
	require.NotNil(t, net.ParseIP(serviceIP), "the store's ClusterIP: %q", serviceIP)
	assert.ElementsMatch(t, []string{strconv.Itoa(storeServicePort), strconv.Itoa(storeWritePort)},
		strings.Fields(jsonValue(t, nsKagent, "svc/"+storeName, "{.spec.ports[*].port}")), "the Service's ports")
	pod := storePod(t)
	podIP := pod.Status.PodIP
	require.NotNil(t, net.ParseIP(podIP), "the store's pod address: %q", podIP)

	listening := runInStorePod(t, pod.Metadata.Name, image,
		`for p in "$@"; do if timeout 5 bash -c 'exec 3<>/dev/tcp/127.0.0.1/"$1"' _ "$p"; then echo "$p open"; fi; done`,
		strconv.Itoa(storeHTTPSPort), strconv.Itoa(storeWritePort))
	require.Equal(t, fmt.Sprintf("%d open\n%d open\n", storeHTTPSPort, storeWritePort), listening,
		"control: the store listens on both ports")

	const controlKey, writeByService, writeByPod = "control:api", "write by Service address", "write by pod address"
	targets := []probeTarget{
		{key: controlKey, host: apiIP, port: 443},
		{key: "read by Service address", host: serviceIP, port: storeServicePort},
		{key: "read by pod address", host: podIP, port: storeHTTPSPort},
		{key: writeByService, host: serviceIP, port: storeWritePort},
		{key: writeByPod, host: podIP, port: storeWritePort},
	}
	for _, from := range []struct {
		name, namespace, pod string
		labels               map[string]string
		open                 []string
	}{
		{"a pod in default", "default", "drydock-e2e-sprobe", nil, []string{controlKey}},
		{"an unlabelled pod in kagent", nsKagent, "drydock-e2e-sprobe", nil, []string{controlKey}},
		{
			"a pod with the filter's label in kagent", nsKagent, "drydock-e2e-sprobe-filter",
			map[string]string{filterLabel: filterLabelValue},
			[]string{controlKey, writeByService, writeByPod},
		},
	} {
		// Not parallel, and each pod goes with its subtest: the labelled one matches the filter's selector.
		t.Run(from.name, func(t *testing.T) {
			startProbePod(t, from.namespace, from.pod, image, from.labels)
			want := map[string]bool{}
			for _, target := range targets {
				want[target.key] = slices.Contains(from.open, target.key)
			}
			// A new pod's address takes a moment to reach the policy, so what must open is waited for.
			var got map[string]bool
			eventually(t, time.Minute, 3*time.Second, from.name+" reaches what it may", func() (bool, string) {
				got = probeConnectBatchFrom(t, from.namespace, from.pod, targets)
				for _, key := range from.open {
					if !got[key] {
						return false, key + " is closed"
					}
				}
				return true, ""
			})
			assert.Equal(t, want, got, "what %s connects to (true is open)", from.name)
		})
	}
}

// TestSnapshotStoreDNS reads the one line that lets a sandbox's resolver answer for the store:
// make orchestration adds it to CoreDNS's configuration.
func TestSnapshotStoreDNS(t *testing.T) {
	requireSnapshotStore(t)
	corefile := kubectl(t, "-n", "kube-system", "get", "configmap/coredns", "-o", "jsonpath={.data.Corefile}")
	var found, naming []int
	lines := strings.Split(corefile, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
		if lines[i] == storeDNSLine {
			found = append(found, i)
		}
		if strings.Contains(lines[i], storeName) {
			naming = append(naming, i)
		}
	}
	require.Len(t, found, 1, "the Corefile holds %q exactly once:\n%s", storeDNSLine, corefile)
	assert.Equal(t, found, naming, "no other line names the store:\n%s", corefile)
	require.Positive(t, found[0])
	assert.Equal(t, "ready", lines[found[0]-1], "the line follows ready:\n%s", corefile)
}
