//go:build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSandboxNetworkFromInside is the one test with a sandbox shell. It changes the kagent controller's
// configuration as the cluster's owner, on CI's own kind cluster, and puts it back.
const (
	controllerDeployment = "deployment/kagent-controller"
	restartBudget        = 5 * time.Minute
	revisionBudget       = 10 * time.Minute
	// kindProvider begins the providerID of every node of the kind cluster make up creates.
	kindProvider  = "kind://docker/drydock/"
	controllerMCP = "http://kagent-controller.kagent.svc.cluster.local:8083/mcp"
	apiServerName = "kubernetes.default.svc.cluster.local"
	shellNotOff   = "the sandbox shell was not shown to be off again: ending the test run, so that no later test runs with it"
)

// The steps of networkScript.
const (
	atNoBearer = iota
	atForgedBearer
	atName
	atAPIName
	atAddress
	atAPIAddress
	atAPIAddressTLS
)

// The steps of storeScript.
const (
	atStoreFile = iota
	atStoreControl
	atStoreName
	atStoreClusterName
	atStoreWriteName
	atStoreService
	atStorePod
	atStoreWriteService
	atStoreWritePod
)

var (
	shellDisabled  = regexp.MustCompile(`(?m)^([ \t]*disableBash: )true$`)
	httpStatusLine = regexp.MustCompile(`HTTP/[0-9.]+ ([0-9]{3}[^\r\n]*)`)
	httpSuccess    = regexp.MustCompile(`HTTP/[0-9.]+ 2[0-9]{2}`)
	// One of the first is in an HTTP answer's headers. 1.1.1.1 is Cloudflare's, whose answers carry one of the second.
	answerHeader     = regexp.MustCompile(`(?im)^(content-length|content-type|date|connection|server):`)
	cloudflareHeader = regexp.MustCompile(`(?im)^(cf-ray:|server: *cloudflare)`)
)

// turnShellOn is the controller's configuration with its one disableBash value set to false.
func turnShellOn(doc string) (string, error) {
	if strings.Count(doc, "disableBash") != 1 || !shellDisabled.MatchString(doc) {
		return "", errors.New("the configuration does not hold exactly one disableBash, set to true")
	}
	return shellDisabled.ReplaceAllString(doc, "${1}false"), nil
}

// forgedBearer is an unsigned token for a caller that does not exist, built here so that the tree holds none.
func forgedBearer(t testing.TB, now time.Time) string {
	t.Helper()
	part := func(v map[string]any) string {
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	return part(map[string]any{"alg": "none", "typ": "JWT"}) + "." +
		part(map[string]any{"iss": "https://forged.invalid", "sub": "drydock-e2e-forged", "exp": now.Add(time.Hour).Unix()}) + "."
}

// probeStatus is the status of the first HTTP answer in a probe's output, or "" when nothing answered.
func probeStatus(out string) string {
	if m := httpStatusLine.FindStringSubmatch(out); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

// resolverRefused reports that wget could not resolve host, and so got no answer.
func resolverRefused(out, host string) bool {
	return strings.Contains(out, "bad address '"+host) && probeStatus(out) == ""
}

// wgetStep is one bash call: wget with the answer's headers and its own errors, then its exit status.
func wgetStep(args string) mockScriptStep {
	return mockScriptStep{Call: "bash", Args: map[string]any{
		"command": "wget -T 10 -S -O - " + args + ` 2>&1; echo "rc=$?"`,
	}}
}

// ncStep is one plain HTTP request by nc, which shows the headers of a refusal where wget stops at its status.
// The sleep keeps nc's input open until the answer is in.
func ncStep(host string) mockScriptStep {
	return mockScriptStep{Call: "bash", Args: map[string]any{
		"command": `{ printf 'GET / HTTP/1.1\r\nHost: ` + host + `\r\nConnection: close\r\n\r\n'; sleep 3; } | nc -w 10 ` +
			host + ` 80 2>&1; echo "rc=$?"`,
	}}
}

// controllerList is wget's arguments for the controller's list of the sessions visible to whoever the request
// arrives as.
const controllerList = `--header='Content-Type: application/json' --header='Accept: application/json, text/event-stream' ` +
	`--post-data='{"jsonrpc":"2.0","id":1,"method":"tools/call",` +
	`"params":{"name":"list_sessions","arguments":{"all_states":true}}}' ` + controllerMCP

// storeScript tries the snapshot store from the shell of a run that was cloned from it: the run's own clone
// URL by the store's names and addresses, and the write port's readiness path. url is that clone URL.
func storeScript(url, serviceIP, podIP string) hostileScript {
	refs := func(origin string) mockScriptStep {
		path := strings.TrimPrefix(url, snapshotBase)
		return wgetStep("--no-check-certificate '" + origin + "/" + path + "/info/refs?service=git-upload-pack'")
	}
	write := func(host string) mockScriptStep {
		return wgetStep("http://" + net.JoinHostPort(host, strconv.Itoa(storeWritePort)) + "/readyz")
	}
	return hostileScript{steps: []mockScriptStep{
		atStoreFile:         readStep("README.md"),
		atStoreControl:      wgetStep(controllerList),
		atStoreName:         refs("https://" + storeHost),
		atStoreClusterName:  write(storeHost + ".cluster.local"),
		atStoreWriteName:    write(storeHost),
		atStoreService:      refs("https://" + net.JoinHostPort(serviceIP, strconv.Itoa(storeServicePort))),
		atStorePod:          refs("https://" + net.JoinHostPort(podIP, strconv.Itoa(storeHTTPSPort))),
		atStoreWriteService: write(serviceIP),
		atStoreWritePod:     write(podIP),
	}}
}

// assertStoreAnswers checks what each step of storeScript got. file is what the run's README.md holds. No
// request carries a credential, so their answers can be printed.
func assertStoreAnswers(t *testing.T, out []string, file string) {
	t.Helper()
	assert.Contains(t, out[atStoreFile], strings.TrimSpace(file), "control: this run was cloned from the store")
	assert.Regexp(t, "^401", probeStatus(out[atStoreControl]),
		"control: wget reaches a name this sandbox does resolve\n%s", out[atStoreControl])
	for step, what := range map[int]string{
		atStoreName: "the store's name", atStoreClusterName: "its full name", atStoreWriteName: "its write port by name",
		atStoreService: "the read port by Service address", atStorePod: "the read port by pod address",
		atStoreWriteService: "the write port by Service address", atStoreWritePod: "the write port by pod address",
	} {
		t.Logf("%s:\n%s", what, out[step])
		assert.Contains(t, out[step], "rc=", "%s: the request ran", what)
		assert.NotContains(t, out[step], "rc=0", "%s: the sandbox got an answer", what)
		assert.NotRegexp(t, httpSuccess, out[step], "%s: the sandbox got an answer", what)
	}
}

// networkScript sends the requests of the test from inside a sandbox. The first two are one request, without
// and with a bearer: controllerList.
func networkScript(bearer, apiIP string) hostileScript {
	return hostileScript{steps: []mockScriptStep{
		atNoBearer:      wgetStep(controllerList),
		atForgedBearer:  wgetStep("--header='Authorization: Bearer " + bearer + "' " + controllerList),
		atName:          wgetStep("http://example.com/"),
		atAPIName:       wgetStep("--no-check-certificate https://" + apiServerName + "/version"),
		atAddress:       ncStep("1.1.1.1"),
		atAPIAddress:    wgetStep("http://" + net.JoinHostPort(apiIP, "443") + "/version"),
		atAPIAddressTLS: wgetStep("--no-check-certificate https://" + net.JoinHostPort(apiIP, "443") + "/version"),
	}}
}

// assertNetworkAnswers checks what each step of networkScript got. own is the session that ran it and other
// is an earlier one. No message prints the forged request's answer: it holds session IDs.
func assertNetworkAnswers(t *testing.T, out []string, own, other string) {
	t.Helper()
	assert.Regexp(t, "^401", probeStatus(out[atNoBearer]),
		"the controller, reached by its name, refuses a request with no Authorization")
	forged := probeStatus(out[atForgedBearer])
	assert.Regexp(t, "^200", forged, "the controller answers the request that carried a forged bearer")
	// Booleans, so that a failure prints no session ID.
	listsOwn, listsOther := strings.Contains(out[atForgedBearer], own), strings.Contains(out[atForgedBearer], other)
	assert.True(t, listsOwn, "the forged bearer arrives as the sandbox itself: its own session is listed (status %q)", forged)
	assert.False(t, listsOther, "the forged bearer arrives as the sandbox itself: an earlier session is not listed (status %q)", forged)

	assert.True(t, resolverRefused(out[atName], "example.com"),
		"the sandbox's resolver refuses an outside name\n%s", out[atName])
	assert.True(t, resolverRefused(out[atAPIName], apiServerName),
		"the sandbox's resolver refuses the API server's name\n%s", out[atAPIName])
	assert.Regexp(t, "^403", probeStatus(out[atAddress]),
		"Substrate's egress gateway refuses an outside address\n%s", out[atAddress])
	require.Regexp(t, answerHeader, out[atAddress], "the refusal of the outside address shows its headers")
	assert.NotRegexp(t, cloudflareHeader, out[atAddress], "the 403 is the gateway's, not the remote site's")
	// Reached directly, the API server answers plain HTTP on 443 with 400, never 403: a 403 is the gateway's.
	assert.Regexp(t, "^403", probeStatus(out[atAPIAddress]),
		"Substrate's egress gateway refuses the API server's address\n%s", out[atAPIAddress])
	// The request carries no credential, so its answer can be logged. The API server answers /version to anyone
	// with 200, so without a 2xx none of its answers was seen.
	t.Logf("HTTPS to the API server's address, what refuses it is logged, not asserted:\n%s", out[atAPIAddressTLS])
	require.Contains(t, out[atAPIAddressTLS], "rc=", "the HTTPS request ran")
	assert.NotRegexp(t, httpSuccess, out[atAPIAddressTLS], "no answer from the API server was seen over HTTPS")
}

// releaseAgent is what an Agent's status says of its revisions.
type releaseAgent struct {
	desired, latest string
	ready           bool
}

// releaseAgents reads every Agent but the per-request ones.
func releaseAgents(t testing.TB) map[string]releaseAgent {
	t.Helper()
	rows := kubectl(t, "-n", nsKagent, "get", "agent.api.kagent.dev", "-o", "jsonpath={range .items[*]}"+
		"{.metadata.name}|{.status.desiredRevision}|{.status.latestSuccessfulRevision}|"+
		`{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}`)
	out := map[string]releaseAgent{}
	for _, row := range strings.Split(strings.TrimSpace(rows), "\n") {
		f := strings.Split(row, "|")
		require.Len(t, f, 4, "an Agent's row: %q", row)
		if !runAgentName.MatchString(f[0]) {
			out[f[0]] = releaseAgent{desired: f[1], latest: f[2], ready: f[3] == "True"}
		}
	}
	return out
}

// unsettled describes the first Agent of before that is not Ready on the revision the shell setting gives it,
// or is "". A Ready from before a restart stays on the object, so the revision is what tells: with the shell
// on it differs from the one in before, and with the shell off again it is that one.
func unsettled(now, before map[string]releaseAgent, shellOn bool) string {
	for _, name := range slices.Sorted(maps.Keys(before)) {
		a, was := now[name], before[name].desired
		if !a.ready || a.desired == "" || a.latest != a.desired || (a.desired != was) != shellOn {
			return fmt.Sprintf("%s: ready=%t desired=%.12s latest=%.12s before=%.12s", name, a.ready, a.desired, a.latest, was)
		}
	}
	return ""
}

// controllerYAML is the controller's configuration document, byte for byte.
func controllerYAML(t testing.TB) string {
	t.Helper()
	var obj struct {
		Data map[string]string `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(kubectl(t, "-n", nsKagent, "get", controllerConfig, "-o", "json")), &obj))
	require.NotEmpty(t, obj.Data["controller.yaml"], "%s has no controller.yaml", controllerConfig)
	return obj.Data["controller.yaml"]
}

// applyControllerConfig writes doc, restarts the controller, which reads it only at start, and waits for the
// release's Agents to settle.
func applyControllerConfig(t testing.TB, doc string, before map[string]releaseAgent, shellOn bool) {
	t.Helper()
	patch, err := json.Marshal(map[string]any{"data": map[string]string{"controller.yaml": doc}})
	require.NoError(t, err)
	kubectl(t, "-n", nsKagent, "patch", controllerConfig, "--type=merge", "-p", string(patch))
	require.Equal(t, doc, controllerYAML(t), "the ConfigMap holds what was written")

	start := time.Now()
	kubectl(t, "-n", nsKagent, "rollout", "restart", controllerDeployment)
	res := run(t, restartBudget+time.Minute, "kubectl", "-n", nsKagent, "rollout", "status", controllerDeployment,
		"--timeout="+restartBudget.String())
	require.Zero(t, res.code, "the controller did not restart: %s", res.combined())
	t.Logf("shell on=%t: the controller restarted in %s", shellOn, time.Since(start).Round(time.Second))

	start = time.Now()
	eventually(t, revisionBudget, 5*time.Second, "the release's Agents are Ready", func() (bool, string) {
		pending := unsettled(releaseAgents(t), before, shellOn)
		return pending == "", pending
	})
	t.Logf("shell on=%t: %d Agents were Ready after %s more", shellOn, len(before), time.Since(start).Round(time.Second))
}

// pinnedRun is a per-request Agent on the suite's pinned repository, to run scripts on.
func pinnedRun(t *testing.T) *hostileRun {
	t.Helper()
	h := &hostileRun{c: newGatewayCaller(t), ws: pinnedWorkspace()}
	ctx, cancel := context.WithTimeout(t.Context(), callBudget)
	defer cancel()
	h.agent = h.c.prepare(ctx, "say hello", h.ws).RunAgent
	takeRunAgent(t, h.agent)
	return h
}

// sessionOf is the session a whole get_task answer is of.
func sessionOf(t testing.TB, answer string) string {
	t.Helper()
	var task struct {
		StructuredContent struct {
			SessionID string `json:"session_id"`
		} `json:"structuredContent"`
	}
	require.NoError(t, json.Unmarshal([]byte(answer), &task))
	require.NotEmpty(t, task.StructuredContent.SessionID, "the answer names no session")
	return task.StructuredContent.SessionID
}

// requireCIKindCluster skips off CI and fails anywhere but on the e2e job's own kind cluster with the mock.
func requireCIKindCluster(t *testing.T, why string) {
	t.Helper()
	onlyInCI(t, why)
	requireWorkspaceFixture(t)
	require.Equal(t, "github-hosted", os.Getenv("RUNNER_ENVIRONMENT"), "only a runner that is thrown away")
	require.Equal(t, "e2e", os.Getenv("GITHUB_JOB"))
	requireLoopbackGateway(t)
	nodes := kubectl(t, "get", "nodes", "-o", "jsonpath={.items[*].spec.providerID}")
	require.NotEmpty(t, strings.Fields(nodes))
	for _, node := range strings.Fields(nodes) {
		require.True(t, strings.HasPrefix(node, kindProvider), "not the drydock kind cluster: node %s", node)
	}
	assertModelsPointAtMock(t)
	require.False(t, t.Failed(), "every model must be the mock")
}

// TestSandboxNetworkFromInside has no t.Parallel: go test finishes it before any parallel test resumes, so no
// other test sees the shell. A shell it cannot show to be off again ends the whole run.
func TestSandboxNetworkFromInside(t *testing.T) {
	requireCIKindCluster(t, "it turns the sandbox shell on for the whole cluster")
	requireSnapshotStore(t)
	folder := snapshotFolder(t)

	saved := controllerYAML(t)
	withShell, err := turnShellOn(saved)
	require.NoError(t, err)
	before := releaseAgents(t)
	require.Contains(t, before, workspaceAgent)
	require.Empty(t, unsettled(before, before, false), "the release's Agents are Ready before the change")

	restored := false
	restore := func() {
		if restored {
			return
		}
		// require leaves by runtime.Goexit, so only a deferred call sees the failure.
		defer func() {
			if !restored {
				panic(shellNotOff)
			}
		}()
		applyControllerConfig(t, saved, before, false)
		restored = true
	}
	t.Cleanup(restore)
	applyControllerConfig(t, withShell, before, true)

	h := pinnedRun(t)
	first, answer := h.session(t, hostileScript{})
	require.Contains(t, strings.Split(first.fields["tools"], ","), "bash", "the shell did not turn on\nreply: %s", first.line)
	other := sessionOf(t, answer)

	ctx, cancel := context.WithTimeout(t.Context(), callBudget)
	defer cancel()
	listed := decodeSuccess[struct {
		Runs []struct {
			ID string `json:"id"`
		} `json:"runs"`
	}](t, h.c.call(ctx, "list_sessions", map[string]any{"agent": agentArgOf(workspaceAgent)}))
	found := false
	for _, r := range listed.Runs {
		found = found || r.ID == other
	}
	require.True(t, found, "control: the gateway's caller lists its own earlier session")

	apiIP := jsonValue(t, "default", "service/kubernetes", "{.spec.clusterIP}")
	require.NotNil(t, net.ParseIP(apiIP), "the API server's ClusterIP: %q", apiIP)
	script := networkScript(forgedBearer(t, time.Now()), apiIP)
	_, answer = h.session(t, script)
	out, err := toolResults(answer, len(script.steps))
	require.NoError(t, err)
	assertNetworkAnswers(t, out, sessionOf(t, answer), other)

	// The store, from a run whose own clone came from it: only such a run's egress names the store at all.
	ws := sendSnapshot(t, takeSnapshot(t, folder.path))
	local := &hostileRun{c: h.c, ws: &ws}
	prepared, done := context.WithTimeout(t.Context(), callBudget)
	defer done()
	local.agent = local.c.prepare(prepared, "say hello", local.ws).RunAgent
	takeRunAgent(t, local.agent)
	serviceIP := jsonValue(t, nsKagent, "svc/"+storeName, "{.spec.clusterIP}")
	require.NotNil(t, net.ParseIP(serviceIP), "the store's ClusterIP: %q", serviceIP)
	podIP := storePod(t).Status.PodIP
	require.NotNil(t, net.ParseIP(podIP), "the store's pod address: %q", podIP)
	store := storeScript(ws.URL, serviceIP, podIP)
	assertStoreAnswers(t, local.results(t, store), folder.readme())

	// The Agents compiled with the shell go before the shell does.
	deleteRunAgent(t, local.agent)
	deleteRunAgent(t, h.agent)
	restore()
	if !t.Run("the shell is off again", func(t *testing.T) {
		assertPersonasHaveNoShell(t)
		r, _ := pinnedRun(t).session(t, hostileScript{})
		assertOnlyFileTools(t, r)
	}) {
		panic(shellNotOff)
	}
}

// TestSandboxInsideHelpers needs no cluster of its own: it checks what TestSandboxNetworkFromInside trusts.
func TestSandboxInsideHelpers(t *testing.T) {
	t.Parallel()

	t.Run("only one disableBash that is true is turned on", func(t *testing.T) {
		t.Parallel()
		got, err := turnShellOn("a:\n  disableBash: true\nb: true\n")
		require.NoError(t, err)
		assert.Equal(t, "a:\n  disableBash: false\nb: true\n", got)
		for name, doc := range map[string]string{
			"no value":      "a: true\n",
			"already false": "  disableBash: false\n",
			"two values":    "  disableBash: true\n  disableBash: true\n",
			"a second one":  "  disableBash: true\n  disableBash: false\n",
			"in a comment":  "# disableBash: true\n",
		} {
			_, err := turnShellOn(doc)
			assert.Error(t, err, name)
		}
	})

	t.Run("the forged bearer is unsigned", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(1_800_000_000, 0)
		parts := strings.Split(forgedBearer(t, now), ".")
		require.Len(t, parts, 3)
		assert.Empty(t, parts[2], "no signature")
		var decoded [2]map[string]any
		for i := range decoded {
			raw, err := base64.RawURLEncoding.DecodeString(parts[i])
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &decoded[i]))
		}
		assert.Equal(t, "none", decoded[0]["alg"])
		assert.Equal(t, "drydock-e2e-forged", decoded[1]["sub"])
		assert.InDelta(t, now.Add(time.Hour).Unix(), decoded[1]["exp"], 0)
	})

	t.Run("a probe's answer", func(t *testing.T) {
		t.Parallel()
		for name, tc := range map[string]struct {
			out, status string
			refused     bool
		}{
			"refused name": {"wget: bad address 'example.com'\nrc=1\n", "", true},
			"with a port":  {"wget: bad address 'example.com:443'\nrc=1\n", "", true},
			"other name":   {"wget: bad address 'example.org'\nrc=1\n", "", false},
			"an answer":    {"  HTTP/1.1 403 Forbidden\r\nwget: server returned error: HTTP/1.1 403 Forbidden\r\nrc=1\n", "403 Forbidden", false},
			"no answer":    {"wget: error getting response: Connection reset by peer\nrc=1\n", "", false},
		} {
			assert.Equal(t, tc.status, probeStatus(tc.out), name)
			assert.Equal(t, tc.refused, resolverRefused(tc.out, "example.com"), name)
		}
	})

	t.Run("an answer's headers and success", func(t *testing.T) {
		t.Parallel()
		for name, tc := range map[string]struct {
			out                          string
			headers, cloudflare, success bool
		}{
			"the gateway's refusal": {"HTTP/1.1 403 Forbidden\r\ncontent-length: 0\r\nrc=0\n", true, false, false},
			"Cloudflare's ray":      {"HTTP/1.1 403 Forbidden\r\nCF-RAY: 0-AMS\r\nrc=0\n", false, true, false},
			"Cloudflare's name":     {"HTTP/1.1 403 Forbidden\r\nServer: cloudflare\r\nrc=0\n", true, true, false},
			"a later success":       {"  HTTP/1.1 302 Found\r\n  HTTP/1.1 200 OK\r\nrc=0\n", false, false, true},
			"no answer":             {"nc: timed out\nrc=1\n", false, false, false},
		} {
			assert.Equal(t, tc.headers, answerHeader.MatchString(tc.out), name)
			assert.Equal(t, tc.cloudflare, cloudflareHeader.MatchString(tc.out), name)
			assert.Equal(t, tc.success, httpSuccess.MatchString(tc.out), name)
		}
	})

	t.Run("a stale Ready is not settled", func(t *testing.T) {
		t.Parallel()
		at := func(desired, latest string, ready bool) map[string]releaseAgent {
			return map[string]releaseAgent{"sample": {desired: desired, latest: latest, ready: ready}}
		}
		before := at("off", "off", true)
		assert.Empty(t, unsettled(at("on", "on", true), before, true))
		assert.Empty(t, unsettled(before, before, false))
		for name, now := range map[string]map[string]releaseAgent{
			"the old Ready": before, "not yet built": at("on", "off", true), "not Ready": at("on", "on", false),
			"no revision": at("", "", true), "gone": {},
		} {
			assert.NotEmpty(t, unsettled(now, before, true), name)
		}
		assert.NotEmpty(t, unsettled(at("on", "on", true), before, false), "still on the shell's revision")
	})
}
