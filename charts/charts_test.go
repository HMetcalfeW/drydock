package charts_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/HMetcalfeW/drydock/internal/outputschema"
)

var update = flag.Bool("update", false, "rewrite charts/testdata/golden from the current templates")

const (
	releaseNS = "drydock-inference"
	// testImage is the digest-pinned subscription image every subscription case renders with.
	testImage = "registry.test:5000/drydock/claude-subscription@sha256:" +
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

type object = map[string]any

// rendered is one document of `helm template` output and the template file it came from.
type rendered struct {
	source string
	obj    object
}

type helmResult struct {
	stdout string
	stderr string
	exit   int
}

var (
	chartDir  = mustAbs("drydock")
	goldenDir = mustAbs(filepath.Join("testdata", "golden"))
	repoDir   = mustAbs("..")

	helmOnce sync.Once
	helmPath string
	helmErr  error

	docSplit  = regexp.MustCompile(`(?m)^---[ \t]*$`)
	sourceRe  = regexp.MustCompile(`(?m)^# Source: (\S+)$`)
	secretRe  = regexp.MustCompile(`(?m)^\s*kind:\s*"?Secret"?\s*$`)
	lookupRe  = regexp.MustCompile(`\blookup\b`)
	filesRe   = regexp.MustCompile(`\.Files\b`)
	actionRe  = regexp.MustCompile(`\{\{.*?\}\}`)
	tokenLike = regexp.MustCompile(`sk-[A-Za-z0-9_-]{8,}|sk-ant-|[A-Za-z0-9_+/=-]{40,}`)
)

func mustAbs(rel string) string {
	abs, err := filepath.Abs(rel)
	if err != nil {
		panic(err)
	}
	return abs
}

func pinnedHelmVersion() (string, error) {
	data, err := os.ReadFile(filepath.Join(repoDir, "install", "versions.env")) //nolint:gosec // repo file
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "HELM_VERSION="); ok {
			return strings.TrimSpace(v), nil
		}
	}
	return "", errors.New("HELM_VERSION is not set in install/versions.env")
}

// requireHelm finds helm on PATH and insists it is the pinned version, so goldens always come from
// the same binary.
func requireHelm(t *testing.T) string {
	t.Helper()
	helmOnce.Do(func() {
		want, err := pinnedHelmVersion()
		if err != nil {
			helmErr = err
			return
		}
		path, err := exec.LookPath("helm")
		if err != nil {
			helmErr = errors.New("helm is not on PATH: run make tools; use make test")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		out, err := exec.CommandContext(ctx, path, "version", "--short").Output() //nolint:gosec // helm found on PATH
		if err != nil {
			helmErr = err
			return
		}
		if !strings.HasPrefix(strings.TrimSpace(string(out)), "v"+want) {
			helmErr = errors.New("helm is " + strings.TrimSpace(string(out)) + ", want v" + want + ": run make tools; use make test")
			return
		}
		helmPath = path
	})
	require.NoError(t, helmErr)
	return helmPath
}

// helmTemplate renders the chart as release drydock in the release namespace; later args win.
func helmTemplate(t *testing.T, args ...string) helmResult {
	t.Helper()
	helm := requireHelm(t)
	full := append([]string{"template", "drydock", chartDir, "--namespace", releaseNS}, args...)
	cmd := exec.CommandContext(t.Context(), helm, full...) //nolint:gosec // pinned helm, fixed chart path
	home := t.TempDir()
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"HELM_CACHE_HOME=" + t.TempDir(),
		"HELM_CONFIG_HOME=" + t.TempDir(),
		"HELM_DATA_HOME=" + t.TempDir(),
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	res := helmResult{}
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, "helm did not start")
		res.exit = exitErr.ExitCode()
	}
	res.stdout = stdout.String()
	res.stderr = stderr.String()
	return res
}

func overlay(name string) string {
	return filepath.Join(chartDir, "profiles", name+".yaml")
}

// fixture is a synthetic values overlay under charts/testdata/overlay, standing in for the private file.
func fixture(name string) string {
	return filepath.Join(chartDir, "..", "testdata", "overlay", name+".yaml")
}

func valuesFile(t *testing.T, content string) string {
	t.Helper()
	// os.Root, not os.WriteFile: gosec (G703) sometimes takes content that a test read from a file for a path.
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, root.Close()) })
	require.NoError(t, root.WriteFile("values.yaml", []byte(content), 0o600))
	return filepath.Join(root.Name(), "values.yaml")
}

// parseDocs splits multi-document YAML and drops documents with no object (comments only).
func parseDocs(t *testing.T, text string) []rendered {
	t.Helper()
	var out []rendered
	for _, part := range docSplit.Split(text, -1) {
		var obj object
		require.NoError(t, yaml.Unmarshal([]byte(part), &obj), part)
		if len(obj) == 0 {
			continue
		}
		source := ""
		if m := sourceRe.FindStringSubmatch(part); m != nil {
			source = m[1]
		}
		out = append(out, rendered{source: source, obj: obj})
	}
	return out
}

func str(o object, path ...string) string {
	var cur any = o
	for _, p := range path {
		m, ok := cur.(object)
		if !ok {
			return ""
		}
		cur = m[p]
	}
	s, _ := cur.(string)
	return s
}

func identity(o object) string {
	return strings.Join([]string{
		str(o, "apiVersion"), str(o, "kind"), str(o, "metadata", "namespace"), str(o, "metadata", "name"),
	}, "|")
}

func ofKind(docs []rendered, kind string) []rendered {
	var out []rendered
	for _, d := range docs {
		if str(d.obj, "kind") == kind {
			out = append(out, d)
		}
	}
	return out
}

func named(t *testing.T, docs []rendered, kind, name string) object {
	t.Helper()
	for _, d := range ofKind(docs, kind) {
		if str(d.obj, "metadata", "name") == name {
			return d.obj
		}
	}
	require.Failf(t, "object missing", "%s %s", kind, name)
	return nil
}

// at walks nested maps and slices by key or index and fails the test when the path is absent.
func at(t *testing.T, doc any, path ...any) any {
	t.Helper()
	cur := doc
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, ok := cur.(map[string]any)
			require.True(t, ok, "path %v: %v is not a map", path, cur)
			cur, ok = m[k]
			require.True(t, ok, "path %v: missing %q", path, k)
		case int:
			l, ok := cur.([]any)
			require.True(t, ok && k < len(l), "path %v: no index %d", path, k)
			cur = l[k]
		}
	}
	return cur
}

func collectStrings(doc any) []string {
	switch v := doc.(type) {
	case string:
		return []string{v}
	case map[string]any:
		var out []string
		for _, e := range v {
			out = append(out, collectStrings(e)...)
		}
		return out
	case []any:
		var out []string
		for _, e := range v {
			out = append(out, collectStrings(e)...)
		}
		return out
	}
	return nil
}

func hasKey(doc any, key string) bool {
	switch v := doc.(type) {
	case map[string]any:
		for k, e := range v {
			if k == key || hasKey(e, key) {
				return true
			}
		}
	case []any:
		for _, e := range v {
			if hasKey(e, key) {
				return true
			}
		}
	}
	return false
}

// emptySelector reports whether a podSelector or namespaceSelector anywhere under doc is empty,
// which a NetworkPolicy reads as "every pod" or "every namespace".
func emptySelector(doc any) bool {
	switch v := doc.(type) {
	case map[string]any:
		for k, e := range v {
			if k == "podSelector" || k == "namespaceSelector" {
				if m, ok := e.(map[string]any); ok && len(m) == 0 {
					return true
				}
			}
			if emptySelector(e) {
				return true
			}
		}
	case []any:
		for _, e := range v {
			if emptySelector(e) {
				return true
			}
		}
	}
	return false
}

// renderCase is one golden case: a values selection and what its render must contain.
type renderCase struct {
	name    string
	args    func() []string
	objects int
	// models maps each model to the provider type that serves it.
	models       map[string]string
	subscription bool
	// bedrockURL is the baseURL every bedrock model must carry; empty means none.
	bedrockURL string
	// openrouterMock says every openrouter model must carry the in-release mock baseURL.
	openrouterMock bool
	// decisionModels maps each decision model (api: decisions) to the provider type behind it. Such a
	// model has an AgentgatewayModel and the decisions listener, and no ModelConfig.
	decisionModels map[string]string
	// filterRule says the inference-gateway NetworkPolicy carries the rule for the orchestration filter.
	filterRule bool
	// ownWorkspace names the agents the render's own values declare with workspace: true.
	ownWorkspace []string
	// sample is the model the sample agent uses; empty means claude-opus-5-6.
	sample string
	// efforts maps a model to the reasoningEffort its ModelConfig must carry; a model it does not name carries
	// none, because the chart ships no level and only a values file in the case can set one.
	efforts map[string]string
	// levels names the ModelConfigs "<model>.<level>" the case's agents add by setting their own
	// reasoningEffort; one at max also adds the AgentgatewayModel of that name.
	levels []string
	// build says the case renders with build.enabled on and the shipped build persona.
	build bool
}

var allModels = []string{"claude-haiku-5-5", "claude-opus-5-6", "claude-sonnet-5-5"}

func uniform(providerType string) map[string]string {
	m := map[string]string{}
	for _, name := range allModels {
		m[name] = providerType
	}
	return m
}

func subscriptionArgs() []string {
	return []string{"--set", "subscription.enabled=true", "--set-string", "subscription.image=" + testImage}
}

func reviewArgs() []string {
	return []string{"-f", filepath.Join(chartDir, "personas", "review.yaml")}
}

func orchestrationArgs() []string {
	return append(reviewArgs(), "-f", fixture("orchestration"))
}

// mockArgs is the mock profile: the defaults plus the mock-backed decision model.
func mockArgs() []string {
	return []string{"-f", overlay("mock")}
}

// decisionBuildArgs is decisionOrchestrationArgs with the build persona, so the filter is told of it.
func decisionBuildArgs() []string {
	return append(decisionOrchestrationArgs(), buildArgs()...)
}

// decisionOrchestrationArgs is the mock profile with orchestration on, so the filter has a decision model.
func decisionOrchestrationArgs() []string {
	return append(mockArgs(), orchestrationArgs()...)
}

const (
	fixtureRegion        = "us-east-1"
	fixtureMockURL       = "http://mock-llm.drydock-inference.svc.cluster.local:8080"
	bedrockSecretName    = "bedrock-credentials" //nolint:gosec // the name of a Secret, not a credential
	openrouterSecretName = "openrouter-api-key"  //nolint:gosec // the name of a Secret, not a credential
)

// openrouterMockURL is the only baseURL an openrouter provider accepts: the mock in the release namespace.
func openrouterMockURL(ns string) string {
	return "http://mock-llm." + ns + ".svc.cluster.local:8080/api/v1"
}

// exampleFacts are the choices examples/openrouter-deployment.yaml makes: the hosts and slugs it declares,
// the chat models it serves on OpenRouter, every reasoning effort it sets, the decision model and the model
// the sample agent uses. The chart ships none of them, so the tests read them from the example and an edit
// there is one change; the goldens pin the rendered text.
type exampleFacts struct {
	hosts []string
	slugs map[string]string
	// chat lists, sorted, the models the example serves on OpenRouter that are not decision models.
	chat []string
	// efforts maps every model the example gives a reasoningEffort to that level.
	efforts       map[string]string
	decisionModel string
	sample        string
}

var (
	exampleOnce  sync.Once
	exampleCache exampleFacts
)

func loadExampleFacts() exampleFacts {
	exampleOnce.Do(func() {
		data, err := os.ReadFile(exampleDeploymentPath())
		if err != nil {
			panic(err)
		}
		var doc object
		if err := yaml.Unmarshal(data, &doc); err != nil {
			panic(err)
		}
		provider, _ := at2(doc, "providers", "openrouter").(object)
		hosts, _ := provider["hosts"].([]any)
		for _, h := range hosts {
			exampleCache.hosts = append(exampleCache.hosts, h.(string))
		}
		exampleCache.slugs = map[string]string{}
		ids, _ := provider["modelIds"].(object)
		for name, id := range ids {
			exampleCache.slugs[name] = id.(string)
		}
		exampleCache.efforts = map[string]string{}
		models, _ := doc["models"].(object)
		for name, m := range models {
			entry, _ := m.(object)
			if effort, ok := entry["reasoningEffort"].(string); ok {
				exampleCache.efforts[name] = effort
			}
			if entry["provider"] == "openrouter" && entry["api"] != "decisions" {
				exampleCache.chat = append(exampleCache.chat, name)
			}
		}
		slices.Sort(exampleCache.chat)
		exampleCache.decisionModel, _ = at2(doc, "orchestration", "decisionModel").(string)
		agents, _ := at2(doc, "agents", "sample", "models").([]any)
		if len(agents) == 1 {
			exampleCache.sample, _ = agents[0].(object)["use"].(string)
		}
	})
	return exampleCache
}

// exampleEfforts is every level the example sets, by model: a ModelConfig of a selection that passes the
// example carries the level named here, or none. The chart itself ships no level.
func exampleEfforts() map[string]string { return maps.Clone(loadExampleFacts().efforts) }

// openrouterModels maps each model the openrouter profile with the example serves to the provider type
// behind it: the three Claude names stay on the mock, so the profile cannot leave Claude on a live key.
func openrouterModels() map[string]string {
	m := uniform("mock")
	for _, name := range loadExampleFacts().chat {
		m[name] = "openrouter"
	}
	return m
}

// openrouterDecisionModels is the decision model the example declares, served through OpenRouter.
func openrouterDecisionModels() map[string]string {
	return map[string]string{loadExampleFacts().decisionModel: "openrouter"}
}

// anthropicOpenrouterModels maps each model of the anthropic,openrouter selection to the provider type
// behind it: the three Claude names on anthropic and every OpenRouter model on openrouter.
func anthropicOpenrouterModels() map[string]string {
	m := openrouterModels()
	maps.Copy(m, uniform("anthropic"))
	return m
}

// bedrockOpenrouterModels maps each model of the bedrock,openrouter selection as CI applies it against
// the mock: Opus and Sonnet on bedrock, Haiku on the mock and every OpenRouter model on openrouter.
func bedrockOpenrouterModels() map[string]string {
	m := openrouterModels()
	m["claude-opus-5-6"] = "bedrock"
	m["claude-sonnet-5-5"] = "bedrock"
	return m
}

// openrouterArgs is the openrouter selection: the profile (wiring) and the example deployment, which holds
// the choices the profile no longer carries.
func openrouterArgs() []string {
	return []string{"-f", overlay("openrouter"), "-f", exampleDeploymentPath()}
}

// combinationArgs is how hack/profile.sh applies anthropic,openrouter: the two profile files, then the
// deployment file. The profile files hold disjoint keys, so their order does not matter.
func combinationArgs() []string {
	return []string{"-f", overlay("openrouter"), "-f", overlay("anthropic"), "-f", exampleDeploymentPath()}
}

// reversedCombinationArgs is the same files with the profile files in the other order.
func reversedCombinationArgs() []string {
	return []string{"-f", overlay("anthropic"), "-f", overlay("openrouter"), "-f", exampleDeploymentPath()}
}

// bedrockCombinationArgs is bedrock,openrouter as CI applies it against the mock: the two profile files, the
// example deployment, then the synthetic stand-ins for the private values.
func bedrockCombinationArgs() []string {
	return []string{
		"-f", overlay("openrouter"), "-f", overlay("bedrock"), "-f", exampleDeploymentPath(),
		"-f", fixture("bedrock-mock-endpoint"), "-f", fixture("openrouter-mock-endpoint"),
	}
}

// openrouterEntries is what both transformation lists of an OpenRouter model must hold, written out
// here and not taken from the template: the slug, the fixed routing object, an empty list for plugins
// (OpenRouter refuses null there) and null for the other three keys a caller must not set.
func openrouterEntries(slug string, hosts []string) []any {
	quoted := make([]string, len(hosts))
	for i, h := range hosts {
		quoted[i] = `"` + h + `"`
	}
	return []any{
		object{"field": "model", "expression": `"` + slug + `"`},
		object{
			"field":      "provider",
			"expression": `{"only":[` + strings.Join(quoted, ",") + `],"allow_fallbacks":true,"data_collection":"deny","zdr":true}`,
		},
		object{"field": "models", "expression": "null"},
		object{"field": "route", "expression": "null"},
		object{"field": "plugins", "expression": "[]"},
		object{"field": "preset", "expression": "null"},
	}
}

// maxReasoningEntry is the one entry a <model>.max object holds beyond the six, written out here and not
// taken from the template.
func maxReasoningEntry() object {
	return object{"field": "reasoning", "expression": `{"effort":"max"}`}
}

// personaLevel splits the ModelConfig name of an agent's own level, "<model>.<level>".
func personaLevel(name string) (model, level string) {
	model, level, _ = strings.Cut(name, ".")
	return model, level
}

// decisionsAuthorization is the one request a decision model admits, written out here and not taken from
// the template: a decisions call and nothing else, so a chat or Messages request is refused before it
// is sent on.
var decisionsAuthorization = object{
	"action": "Allow",
	"policy": object{"matchExpressions": []any{`request.method == "POST" && request.path == "/v1/decisions"`}},
}

// openrouterAuthorization is the one request an OpenRouter model admits, written out here and not taken
// from the template: the gateway also accepts other client formats, and nothing proves that the routing
// rules govern them, so everything but a chat completion is refused before it is sent on.
var openrouterAuthorization = object{
	"action": "Allow",
	"policy": object{"matchExpressions": []any{`request.method == "POST" && request.path == "/v1/chat/completions"`}},
}

// claudeAuthorization is what a model on the anthropic or bedrock provider admits, written out here and not
// taken from the template: a chat completion, which kagent sends, and Anthropic Messages. The gateway sends
// about twenty paths on with the provider's credential, so every other one is refused before that.
var claudeAuthorization = object{
	"action": "Allow",
	"policy": object{"matchExpressions": []any{`request.method == "POST" && request.path in ["/v1/chat/completions", "/v1/messages"]`}},
}

// fixtureModelID is the synthetic upstream ID the fixtures give a drydock model name. The Opus ID also names its
// model, so the chart adds it to the gateway's model catalog.
func fixtureModelID(name string) string {
	if name == "claude-opus-5-6" {
		return "us.anthropic.claude-example-" + name + "-v1:0"
	}
	family := strings.Split(strings.TrimPrefix(name, "claude-"), "-")[0]
	return "us.anthropic.claude-example-" + family + "-v1:0"
}

func cases() []renderCase {
	anthropic := func() []string { return []string{"-f", overlay("anthropic")} }
	bedrock := func() []string { return []string{"-f", overlay("bedrock"), "-f", fixture("bedrock")} }
	bedrockMock := func() []string {
		return []string{"-f", overlay("bedrock"), "-f", fixture("bedrock-mock-endpoint")}
	}
	openrouterMock := func() []string {
		return append(openrouterArgs(), "-f", fixture("openrouter-mock-endpoint"))
	}
	facts := loadExampleFacts()
	mixed := map[string]string{"claude-opus-5-6": "anthropic", "claude-sonnet-5-5": "mock", "claude-haiku-5-5": "mock"}
	return []renderCase{
		{
			name: "mock", args: mockArgs, objects: 32, models: uniform("mock"),
			decisionModels: map[string]string{"jev-1-14": "mock"},
		},
		{name: "anthropic", args: anthropic, objects: 29, models: uniform("anthropic")},
		{
			name: "mixed",
			args: func() []string {
				return []string{
					"-f", overlay("anthropic"),
					"--set", "models.claude-sonnet-5-5.provider=mock",
					"--set", "models.claude-haiku-5-5.provider=mock",
				}
			},
			objects: 31, models: mixed,
		},
		{
			name: "mock-subscription", args: subscriptionArgs, objects: 35,
			models: uniform("mock"), subscription: true,
		},
		{
			name:    "anthropic-subscription",
			args:    func() []string { return append(anthropic(), subscriptionArgs()...) },
			objects: 33, models: uniform("anthropic"), subscription: true,
		},
		{name: "bedrock", args: bedrock, objects: 30, models: uniform("bedrock")},
		{
			name: "bedrock-mock-endpoint", args: bedrockMock, objects: 32, bedrockURL: fixtureMockURL,
			models: map[string]string{"claude-opus-5-6": "bedrock", "claude-sonnet-5-5": "bedrock", "claude-haiku-5-5": "mock"},
		},
		{
			name:    "bedrock-subscription",
			args:    func() []string { return append(bedrock(), subscriptionArgs()...) },
			objects: 34, models: uniform("bedrock"), subscription: true,
		},
		{name: "mock-review", args: reviewArgs, objects: 34, models: uniform("mock"), levels: opusHigh()},
		{name: "mock-resilience", args: resilienceArgs, objects: 32, models: uniform("mock")},
		{
			name:    "mock-reasoning-effort",
			args:    func() []string { return []string{"-f", fixture("reasoning-effort")} },
			objects: 31, models: uniform("mock"), efforts: map[string]string{"claude-sonnet-5-5": "high"},
		},
		{
			name: "openrouter", args: openrouterArgs, objects: 49,
			models: openrouterModels(), sample: facts.sample, efforts: exampleEfforts(),
			decisionModels: openrouterDecisionModels(),
		},
		{
			name: "openrouter-mock-endpoint", args: openrouterMock, objects: 49,
			models: openrouterModels(), openrouterMock: true, sample: facts.sample, efforts: exampleEfforts(),
			decisionModels: openrouterDecisionModels(),
		},
		{
			name: "anthropic-openrouter", args: combinationArgs, objects: 47,
			models: anthropicOpenrouterModels(), sample: facts.sample, efforts: exampleEfforts(),
			decisionModels: openrouterDecisionModels(),
		},
		{
			name:    "mock-security-verify",
			args:    func() []string { return personaArgs("security-verify") },
			objects: 34, models: uniform("mock"), levels: opusHigh(),
		},
		{
			// security-review binds to claude-opus-5-6, which every selection serves, so it installs on the
			// defaults.
			name:    "mock-security-review",
			args:    func() []string { return personaArgs("security-review") },
			objects: 34, models: uniform("mock"), levels: opusHigh(),
		},
		{
			// A later file rebinds the persona to a model the case declares (docs/security-review.md).
			name: "mock-security-review-rebound",
			args: func() []string {
				return append(personaArgs("security-review"), "-f", fixture("security-review-rebound"))
			},
			objects: 35, models: reboundModels(),
		},
		{
			// Two self-hosted endpoints beside the mock: one keyless over http, one with a key over https.
			name: "selfhosted", args: selfHostedArgs, objects: 36,
			models: selfHostedModels(), sample: "local-coder", efforts: map[string]string{"local-reviewer": "high"},
			decisionModels: map[string]string{"jev-1-14": "mock"},
		},
		{
			name:    "openrouter-security-audit",
			args:    func() []string { return append(openrouterArgs(), personaArgs("security-audit")...) },
			objects: 57, models: openrouterModels(), sample: facts.sample, efforts: exampleEfforts(),
			decisionModels: openrouterDecisionModels(),
			levels:         []string{"deepseek-v4-pro.xhigh", "deepseek-v4-pro.high", "deepseek-v4-pro.max"},
		},
		{
			// The build persona on the mock and on Bedrock: both gateway models drop x-api-key.
			name:    "mock-build",
			args:    func() []string { return append(mockArgs(), buildArgs()...) },
			objects: 36, models: uniform("mock"), build: true,
			decisionModels: map[string]string{"jev-1-14": "mock"},
		},
		{
			name:    "bedrock-build",
			args:    func() []string { return append(bedrock(), buildArgs()...) },
			objects: 34, models: uniform("bedrock"), build: true,
		},
	}
}

// opusHigh is the ModelConfig a persona at effort high on claude-opus-5-6 adds.
func opusHigh() []string { return []string{"claude-opus-5-6.high"} }

// reboundModels is the three Claude names on the mock and the synthetic model the rebinding fixture declares.
func reboundModels() map[string]string {
	m := uniform("mock")
	m[reboundModel] = "mock"
	return m
}

// reboundModel is the model testdata/overlay/security-review-rebound.yaml declares and binds security-review to.
const reboundModel = "reviewer-synthetic"

// wantEffort is the reasoningEffort the ModelConfig of a model must carry in the case; "" means none.
func (c renderCase) wantEffort(name string) string {
	return c.efforts[name]
}

func (c renderCase) sampleModel() string {
	if c.sample != "" {
		return c.sample
	}
	return "claude-opus-5-6"
}

func (c renderCase) usesMock() bool {
	for _, p := range c.models {
		if p == "mock" {
			return true
		}
	}
	for _, p := range c.decisionModels {
		if p == "mock" {
			return true
		}
	}
	return false
}

func renderOK(t *testing.T, args ...string) string {
	t.Helper()
	res := helmTemplate(t, args...)
	require.Equal(t, 0, res.exit, res.stderr)
	return res.stdout
}

func readGolden(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(goldenDir, name+".yaml")) //nolint:gosec // repo file
	require.NoError(t, err, "missing golden %s: run go test ./charts -update and review the diff", name)
	return string(data)
}

func TestGolden(t *testing.T) {
	if !*update {
		t.Parallel()
	}
	all := append(cases(), renderCase{name: "mock-orchestration", args: decisionOrchestrationArgs, objects: 46},
		renderCase{name: "mock-orchestration-snapshots", args: decisionSnapshotArgs, objects: 50},
		renderCase{name: "mock-orchestration-build", args: decisionBuildArgs, objects: 50})
	if *update {
		require.NoError(t, os.MkdirAll(goldenDir, 0o750))
	}
	for _, c := range all {
		t.Run(c.name, func(t *testing.T) {
			if !*update {
				t.Parallel()
			}
			got := renderOK(t, c.args()...)
			if *update {
				require.NoError(t, os.WriteFile(filepath.Join(goldenDir, c.name+".yaml"), []byte(got), 0o600))
				return
			}
			assert.Equal(t, readGolden(t, c.name), got, "templates changed: run go test ./charts -update and review the diff")
			assert.Len(t, parseDocs(t, got), c.objects)
		})
	}

	t.Run("no stale goldens", func(t *testing.T) {
		if !*update {
			t.Parallel()
		}
		entries, err := os.ReadDir(goldenDir)
		require.NoError(t, err)
		var have, want []string
		for _, e := range entries {
			have = append(have, strings.TrimSuffix(e.Name(), ".yaml"))
		}
		for _, c := range all {
			want = append(want, c.name)
		}
		assert.ElementsMatch(t, want, have)
	})

	t.Run("the comparison tells cases apart", func(t *testing.T) {
		if !*update {
			t.Parallel()
		}
		mock := renderOK(t, mockArgs()...)
		assert.NotEqual(t, readGolden(t, "anthropic"), mock)
		assert.NotEqual(t, readGolden(t, "mixed"), readGolden(t, "anthropic"))
		assert.NotEqual(t, readGolden(t, "bedrock"), readGolden(t, "anthropic"))
		assert.NotEqual(t, readGolden(t, "bedrock"), readGolden(t, "bedrock-mock-endpoint"))
		assert.NotEqual(t, readGolden(t, "openrouter"), readGolden(t, "openrouter-mock-endpoint"))
		assert.NotEqual(t, readGolden(t, "openrouter"), mock)
		assert.NotEqual(t, readGolden(t, "openrouter-mock-endpoint"), mock)
		assert.NotEqual(t, readGolden(t, "mock"), readGolden(t, "mock-orchestration"))
		assert.NotEqual(t, readGolden(t, "anthropic-openrouter"), readGolden(t, "openrouter"))
		assert.NotEqual(t, readGolden(t, "anthropic-openrouter"), readGolden(t, "anthropic"))
		assert.NotEqual(t, readGolden(t, "anthropic-openrouter"), mock)
	})
}

func TestOverlays(t *testing.T) {
	t.Parallel()
	// The mock profile is the defaults plus the mock-backed decision model, so the profiles are compared
	// with it.
	defaults := renderOK(t, mockArgs()...)
	tests := []struct {
		name string
		args []string
	}{
		{"anthropic differs from the mock profile", []string{"-f", overlay("anthropic")}},
		{"bedrock differs from the mock profile", []string{"-f", overlay("bedrock"), "-f", fixture("bedrock")}},
		{"openrouter with the example differs from the mock profile", openrouterArgs()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.NotEqual(t, defaults, renderOK(t, tt.args...))
		})
	}

	// The profile files are wiring: none of them moves the sample agent, and only the deployment file
	// the example is does.
	t.Run("no profile file moves the sample agent off claude-opus-5-6", func(t *testing.T) {
		t.Parallel()
		for name, args := range map[string][]string{
			"defaults":  nil,
			"mock":      mockArgs(),
			"anthropic": {"-f", overlay("anthropic")},
			"bedrock":   bedrockArgs(),
		} {
			docs := parseDocs(t, renderOK(t, args...))
			assert.Equal(t, "claude-opus-5-6", at(t, named(t, docs, "AgentTemplate", "sample"), "spec", "modelConfig", "name"), name)
		}
	})
	t.Run("the example is what moves the sample agent", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, openrouterArgs()...))
		facts := loadExampleFacts()
		require.NotEmpty(t, facts.sample)
		assert.NotEqual(t, "claude-opus-5-6", facts.sample)
		assert.Equal(t, facts.sample, at(t, named(t, docs, "AgentTemplate", "sample"), "spec", "modelConfig", "name"))
	})
	t.Run("the mock profile differs from the defaults by the decision model only", func(t *testing.T) {
		t.Parallel()
		plain := parseDocs(t, renderOK(t))
		mock := parseDocs(t, defaults)
		assert.Nil(t, find(plain, "AgentgatewayModel", "jev-1-14"), "the defaults hold no decision model")
		require.NotNil(t, find(mock, "AgentgatewayModel", "jev-1-14"))
		var rest []rendered
		for _, d := range mock {
			if str(d.obj, "metadata", "name") != "jev-1-14" && str(d.obj, "kind") != "Gateway" {
				rest = append(rest, d)
			}
		}
		var plainRest []rendered
		for _, d := range plain {
			if str(d.obj, "kind") != "Gateway" {
				plainRest = append(plainRest, d)
			}
		}
		assert.Equal(t, plainRest, rest)
	})
}

func nullModels(aliases ...string) []string {
	var args []string
	for _, a := range aliases {
		args = append(args, "--set", "models."+a+"=null")
	}
	return args
}

// TestNullRemovesAModel covers a null under models. Helm deletes a null only for a key the chart
// defaults, so a model a profile added keeps its null; the chart reads a null entry as "removed", which
// is what lets hack/profile.sh drop the OpenRouter models with --set models.<name>=null.
func TestNullRemovesAModel(t *testing.T) {
	t.Parallel()
	names := func(docs []rendered, kind string) []string {
		var out []string
		for _, d := range ofKind(docs, kind) {
			out = append(out, str(d.obj, "metadata", "name"))
		}
		return out
	}

	t.Run("a null on a model a profile added removes its objects and nothing else", func(t *testing.T) {
		t.Parallel()
		chat := loadExampleFacts().chat
		require.Greater(t, len(chat), 1)
		removed := chat[len(chat)-1]
		require.NotEqual(t, loadExampleFacts().sample, removed, "an agent still uses the sample model")
		before := parseDocs(t, renderOK(t, openrouterArgs()...))
		after := parseDocs(t, renderOK(t, append(openrouterArgs(), nullModels(removed)...)...))
		var want []rendered
		for _, d := range before {
			kind, name := str(d.obj, "kind"), str(d.obj, "metadata", "name")
			if (kind == "AgentgatewayModel" || kind == "ModelConfig") && name == removed {
				continue
			}
			want = append(want, d)
		}
		require.Len(t, want, len(before)-2)
		assert.Equal(t, want, after, "a null model with an agent not using it renders without it")
		assert.NotContains(t, names(after, "AgentgatewayModel"), removed)
		assert.NotContains(t, names(after, "ModelConfig"), removed)
	})

	t.Run("a null on the Claude models behaves as before", func(t *testing.T) {
		t.Parallel()
		for _, name := range allModels {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				// sample uses claude-opus-5-6, so it moves to another model when opus is the one removed.
				args := nullModels(name)
				if name == "claude-opus-5-6" {
					args = append(args, "--set", "agents.sample.models[0].use=claude-sonnet-5-5")
				}
				docs := parseDocs(t, renderOK(t, args...))
				want := slices.DeleteFunc(slices.Clone(allModels), func(n string) bool { return n == name })
				assert.ElementsMatch(t, want, names(docs, "AgentgatewayModel"))
				assert.ElementsMatch(t, want, names(docs, "ModelConfig"))
			})
		}
	})

	t.Run("every model removed leaves no mock deployed", func(t *testing.T) {
		t.Parallel()
		facts := loadExampleFacts()
		docs := parseDocs(t, renderOK(t, append(openrouterArgs(), nullModels(allModels...)...)...))
		assert.Empty(t, ofKind(docs, "Deployment"), "a null model does not keep mock-llm deployed")
		assert.ElementsMatch(t, append(slices.Clone(facts.chat), facts.decisionModel), names(docs, "AgentgatewayModel"))
	})

	t.Run("an agent still using a null model is refused", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			args    []string
			wantErr string
		}{
			{
				"sample, set on the command line",
				append(openrouterArgs(), nullModels(loadExampleFacts().sample)...),
				fmt.Sprintf("agents.sample.models: %q is not declared under models", loadExampleFacts().sample),
			},
			{
				"sample, with the mock profile beside the openrouter selection",
				append(append(mockArgs(), openrouterArgs()...), nullModels(loadExampleFacts().sample)...),
				fmt.Sprintf("agents.sample.models: %q is not declared under models", loadExampleFacts().sample),
			},
			{
				"the review persona",
				append(append(reviewArgs(), "--set", "agents.sample.models[0].use=claude-sonnet-5-5"), nullModels("claude-opus-5-6")...),
				`agents.review.models: "claude-opus-5-6" is not declared under models`,
			},
			{
				"the triage persona",
				append(triageArgs(), nullModels("claude-haiku-5-5")...),
				`agents.triage.models: "claude-haiku-5-5" is not declared under models`,
			},
			{
				"sample, with the schema skipped",
				append(append([]string{"--skip-schema-validation"}, openrouterArgs()...), nullModels(loadExampleFacts().sample)...),
				fmt.Sprintf("agents.sample.models: %q is not declared under models", loadExampleFacts().sample),
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				res := helmTemplate(t, tt.args...)
				assert.NotEqual(t, 0, res.exit, "must be rejected")
				assert.Empty(t, res.stdout, "nothing renders")
				assert.Contains(t, res.stderr, tt.wantErr)
			})
		}
	})

	// Only a null means "removed". An empty map is a model with no provider and fails validation, whether
	// or not an agent names it, with the schema on or off.
	t.Run("an empty model is not a removed model", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name   string
			values string
		}{
			{"unused", "models:\n  extra: {}\n"},
			{"named by an agent", "models:\n  extra: {}\nagents:\n  sample:\n    models:\n      - use: extra\n"},
		}
		for _, tt := range tests {
			t.Run(tt.name+" with the schema skipped", func(t *testing.T) {
				t.Parallel()
				res := helmTemplate(t, "--skip-schema-validation", "-f", valuesFile(t, tt.values))
				assert.NotEqual(t, 0, res.exit, "must be rejected")
				assert.Empty(t, res.stdout, "nothing renders")
				assert.Contains(t, res.stderr, "inference/models.yaml")
			})
			t.Run(tt.name+" with the schema on", func(t *testing.T) {
				t.Parallel()
				res := helmTemplate(t, "-f", valuesFile(t, tt.values))
				assert.NotEqual(t, 0, res.exit, "must be rejected")
				assert.Empty(t, res.stdout, "nothing renders")
				assert.Contains(t, res.stderr, "/models/extra")
			})
		}
		t.Run("a null in the same place is removed", func(t *testing.T) {
			t.Parallel()
			docs := parseDocs(t, renderOK(t, "--skip-schema-validation", "-f", valuesFile(t, "models:\n  extra: null\n")))
			assert.Nil(t, find(docs, "AgentgatewayModel", "extra"))
			assert.Nil(t, find(docs, "ModelConfig", "extra"))
			assert.Len(t, ofKind(docs, "AgentgatewayModel"), 3)
		})
	})

	t.Run("a model that is neither an object nor null is still rejected", func(t *testing.T) {
		t.Parallel()
		for _, value := range []string{"foo", "1", "true", "[a]"} {
			res := helmTemplate(t, "-f", valuesFile(t, "models:\n  extra: "+value+"\n"))
			assert.NotEqual(t, 0, res.exit, value)
			assert.Empty(t, res.stdout, value)
			assert.Contains(t, res.stderr, "/models/extra", value)
		}
	})
}

// TestCombinedOverlays pins how the profile files layer when hack/profile.sh applies one Claude backend
// together with openrouter. Their keys are disjoint (the Claude backend's file holds the three Claude names,
// the openrouter file only its provider), so the order of the profile files does not change the render; the
// deployment file, which holds the OpenRouter models, goes after them.
func TestCombinedOverlays(t *testing.T) {
	facts := loadExampleFacts()
	// The chat models, and the decision model beside them: the latter is provider Custom, has no ModelConfig
	// and stays in a combination because the Claude backends' files say nothing of it.
	decision := facts.decisionModel
	all := slices.Sorted(maps.Keys(facts.slugs))
	aliases := facts.chat
	require.NotEmpty(t, aliases)
	require.Contains(t, all, decision)
	combination := caseNamed(t, "anthropic-openrouter")

	t.Run("profile order does not matter", func(t *testing.T) {
		tests := []struct {
			name string
			args []string
		}{
			{"openrouter then anthropic", combinationArgs()},
			{"anthropic then openrouter", reversedCombinationArgs()},
		}
		want := readGolden(t, "anthropic-openrouter")
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				assert.Equal(t, want, renderOK(t, tt.args...))
			})
		}
	})

	t.Run("the combination serves each name from its own provider", func(t *testing.T) {
		docs := parseDocs(t, renderOK(t, combinationArgs()...))
		for _, name := range allModels {
			model := named(t, docs, "AgentgatewayModel", name)
			assert.Equal(t, "Anthropic", at(t, model, "spec", "provider"), name)
			assert.Equal(t, "anthropic-api-key", at(t, model, "spec", "policies", "auth", "secretRef", "name"), name)
		}
		for _, name := range aliases {
			model := named(t, docs, "AgentgatewayModel", name)
			assert.Equal(t, "Openrouter", at(t, model, "spec", "provider"), name)
			assert.Equal(t, openrouterSecretName, at(t, model, "spec", "policies", "auth", "secretRef", "name"), name)
		}
		assert.Len(t, ofKind(docs, "AgentgatewayModel"), len(allModels)+len(all))
		assert.Len(t, ofKind(docs, "ModelConfig"), len(allModels)+len(aliases))
		assert.Equal(t, "Custom", at(t, named(t, docs, "AgentgatewayModel", decision), "spec", "provider"), "the decision model stays")
		assert.Nil(t, find(docs, "Deployment", "mock-llm"), "no Claude name uses the mock, so none is deployed")
		assert.Nil(t, find(docs, "Service", "mock-llm"), "no Claude name uses the mock, so none is deployed")
		sample := named(t, docs, "AgentTemplate", "sample")
		assert.Equal(t, combination.sampleModel(), at(t, sample, "spec", "modelConfig", "name"))
		assert.Equal(t, facts.sample, combination.sampleModel(), "the example moves the sample agent, no profile file does")
	})

	// What CI installs: bedrock beside openrouter, both pointed at the in-cluster mock by synthetic
	// fixtures. There is no golden for it; the invariants and the checks below are the claim.
	ci := renderCase{
		name: "bedrock-openrouter", args: bedrockCombinationArgs, objects: 50,
		models: bedrockOpenrouterModels(), bedrockURL: fixtureMockURL, openrouterMock: true,
		sample: facts.sample, efforts: exampleEfforts(), decisionModels: openrouterDecisionModels(),
	}
	t.Run("bedrock then openrouter as CI applies it", func(t *testing.T) {
		docs := parseDocs(t, renderOK(t, ci.args()...))
		require.Len(t, docs, ci.objects)
		assert.Empty(t, violations(t, docs, ci, releaseNS))
		for _, name := range []string{"claude-opus-5-6", "claude-sonnet-5-5"} {
			model := named(t, docs, "AgentgatewayModel", name)
			assert.Equal(t, "Bedrock", at(t, model, "spec", "provider"), name)
			assert.Equal(t, bedrockSecretName, at(t, model, "spec", "policies", "auth", "aws", "secretRef", "name"), name)
			assert.Equal(t, fixtureMockURL, at(t, model, "spec", "baseURL"), name)
		}
		assert.Equal(t, "OpenAI", at(t, named(t, docs, "AgentgatewayModel", "claude-haiku-5-5"), "spec", "provider"))
		for _, name := range aliases {
			model := named(t, docs, "AgentgatewayModel", name)
			assert.Equal(t, "Openrouter", at(t, model, "spec", "provider"), name)
			assert.Equal(t, openrouterSecretName, at(t, model, "spec", "policies", "auth", "secretRef", "name"), name)
			assert.Equal(t, openrouterMockURL(releaseNS), at(t, model, "spec", "baseURL"), name)
		}
		sample := named(t, docs, "AgentTemplate", "sample")
		assert.Equal(t, facts.sample, at(t, sample, "spec", "modelConfig", "name"))
		assert.NotNil(t, find(docs, "Deployment", "mock-llm"), "Haiku and the fixtures use the mock")
	})

	t.Run("bedrock with openrouter in either profile order renders the same", func(t *testing.T) {
		swapped := []string{
			"-f", overlay("bedrock"), "-f", overlay("openrouter"), "-f", exampleDeploymentPath(),
			"-f", fixture("bedrock-mock-endpoint"), "-f", fixture("openrouter-mock-endpoint"),
		}
		assert.Equal(t, renderOK(t, bedrockCombinationArgs()...), renderOK(t, swapped...))
	})

	t.Run("an agent naming a removed OpenRouter model is refused", func(t *testing.T) {
		alias := aliases[len(aliases)-1]
		require.NotEqual(t, facts.sample, alias, "the sample agent still uses its own model")
		agent := valuesFile(t, "agents:\n  zeta:\n    harness: kagent\n    models:\n      - use: "+alias+
			"\n    prompt:\n      text: Be brief.\n")
		docs := parseDocs(t, renderOK(t, slices.Concat(combinationArgs(), []string{"-f", agent})...))
		assert.Equal(t, alias, at(t, named(t, docs, "AgentTemplate", "zeta"), "spec", "modelConfig", "name"),
			"the agent renders while the model is declared")

		res := helmTemplate(t, slices.Concat(combinationArgs(), []string{"-f", agent}, nullModels(alias))...)
		assert.NotEqual(t, 0, res.exit, "must be rejected")
		assert.Empty(t, res.stdout, "nothing renders")
		assert.Contains(t, res.stderr, fmt.Sprintf("agents.zeta.models: %q is not declared under models", alias))
	})
}

func TestSchemaAndValidationRejections(t *testing.T) {
	t.Parallel()
	const canary = "CANARY-not-a-real-key-0123"
	tests := []struct {
		name    string
		values  string
		wantErr string
	}{
		{"unknown top-level key", "foo: 1", "foo"},
		{"network policies toggle", "networkPolicies:\n  enabled: false", "networkPolicies"},
		{"global key", "global:\n  x: 1", "global"},
		{"unknown key in a model", "models:\n  claude-opus-5-6:\n    provider: mock\n    baseURL: http://x", "baseURL"},
		{"unknown key in an agent", "agents:\n  sample:\n    replicas: 2", "replicas"},
		{"unknown key in subscription", "subscription:\n  enabled: false\n  token: x", "token"},
		{"provider type openai", "providers:\n  x:\n    type: openai", "/providers/x/type"},
		{"anthropic without secretRef", "providers:\n  a:\n    type: anthropic", "secretRef"},
		{
			"provider carrying a key",
			"providers:\n  anthropic:\n    type: anthropic\n    secretRef:\n      name: s\n    apiKey: " + canary,
			"apiKey",
		},
		{"secretRef on a mock provider", "providers:\n  mock:\n    type: mock\n    secretRef:\n      name: s", "/providers/mock"},
		{"secretRef with a value", "providers:\n  a:\n    type: anthropic\n    secretRef:\n      name: s\n      value: " + canary, "value"},
		{"secretRef name with uppercase", "providers:\n  a:\n    type: anthropic\n    secretRef:\n      name: Anthropic-Key", "Anthropic-Key"},
		{"secretRef name with underscore", "providers:\n  a:\n    type: anthropic\n    secretRef:\n      name: anthropic_key", "anthropic_key"},
		{"model key with a date suffix", "models:\n  claude-opus-5-6-20251101:\n    provider: mock", "claude-opus-5-6-20251101"},
		{"model key that is not a DNS label", "models:\n  Bad_Name:\n    provider: mock", "Bad_Name"},
		{"models as a list", "models:\n  - a\n  - b", "models"},
		{"model naming an undeclared provider", "models:\n  claude-opus-5-6:\n    provider: nope", `"nope" is not declared under providers`},
		{"agent naming an undeclared model", "agents:\n  sample:\n    models:\n      - use: nope", `"nope" is not declared under models`},
		{"harness claude", "agents:\n  sample:\n    harness: claude", "/agents/sample/harness"},
		{
			"two models on one agent",
			"agents:\n  sample:\n    models:\n      - use: claude-opus-5-6\n      - use: claude-haiku-5-5",
			"models",
		},
		{"empty prompt", "agents:\n  sample:\n    prompt:\n      text: \"\"", "text"},
		{"empty description", "agents:\n  sample:\n    description: \"\"", "description"},
		{"whitespace-only description", "agents:\n  sample:\n    description: \"   \"", "description"},
		{"multiline description", "agents:\n  sample:\n    description: \"a\\nb\"", "description"},
		{"carriage-return description", "agents:\n  sample:\n    description: \"a\\rb\"", "description"},
		{"NUL in description", "agents:\n  sample:\n    description: \"a\\x00b\"", "description"},
		{"ANSI escape in description", "agents:\n  sample:\n    description: \"\\x1b[31mred\\x1b[0m\"", "description"},
		{"vertical tab in description", "agents:\n  sample:\n    description: \"a\\vb\"", "description"},
		{"form feed in description", "agents:\n  sample:\n    description: \"a\\fb\"", "description"},
		{"tab in description", "agents:\n  sample:\n    description: \"a\\tb\"", "description"},
		{"DEL in description", "agents:\n  sample:\n    description: \"a\\x7fb\"", "description"},
		{"NEL in description", "agents:\n  sample:\n    description: \"a\\u0085b\"", "description"},
		{"line separator in description", "agents:\n  sample:\n    description: \"a\\u2028b\"", "description"},
		{"paragraph separator in description", "agents:\n  sample:\n    description: \"a\\u2029b\"", "description"},
		{"NBSP-only description", "agents:\n  sample:\n    description: \"\\u00a0\"", "description"},
		{"Braille blank-only description", "agents:\n  sample:\n    description: \"\\u2800\"", "description"},
		{"zero-width space in description", "agents:\n  sample:\n    description: \"a\\u200bb\"", "description"},
		{"bidi RLO in description", "agents:\n  sample:\n    description: \"a\\u202eb\"", "description"},
		{"replacement character in description", "agents:\n  sample:\n    description: \"a\\ufffdb\"", "description"},
		{"description over 256 characters", "agents:\n  sample:\n    description: " + strings.Repeat("a", 257), "description"},
		{"multibyte description over 256 characters", "agents:\n  sample:\n    description: " + strings.Repeat("🚀", 257), "description"},
		{"numeric description", "agents:\n  sample:\n    description: 123", "description"},
		{"boolean description", "agents:\n  sample:\n    description: true", "description"},
		{"list description", "agents:\n  sample:\n    description: [a]", "description"},
		// A fresh agent is used for null because Helm coalescing deletes a null override of a default key.
		{"null description", "agents:\n  zeta:\n    description: null\n    harness: kagent\n    models:\n      - use: claude-opus-5-6\n    prompt:\n      text: hi", "description"},
		{"object description", "agents:\n  sample:\n    description:\n      text: x", "description"},
		{"subscription enabled without an image", "subscription:\n  enabled: true", "image"},
		{"image with a tag only", "subscription:\n  enabled: true\n  image: registry.test:5000/x:latest", "image"},
		{"image placeholder", "subscription:\n  enabled: true\n  image: SUBSCRIPTION_IMAGE_REF", "image"},
		{
			"image with a 63 character digest",
			"subscription:\n  enabled: true\n  image: registry.test:5000/x@sha256:" + strings.Repeat("a", 63),
			"image",
		},
		{
			"unpinned image while disabled",
			"subscription:\n  enabled: false\n  image: registry.test:5000/x:latest",
			"image",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, "-f", valuesFile(t, tt.values))
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
			assert.NotContains(t, res.stdout+res.stderr, canary, "a rejected value is never echoed")
		})
	}

	t.Run("invalid UTF-8 bytes via --set-file", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "desc.txt")
		require.NoError(t, os.WriteFile(path, []byte("a\x9bb"), 0o600))
		res := helmTemplate(t, "--set-file", "agents.sample.description="+path)
		assert.NotEqual(t, 0, res.exit, "must be rejected")
		assert.Empty(t, res.stdout, "nothing renders")
		assert.Contains(t, res.stderr, "description")
	})
}

// TestTemplateValidation covers the rules drydock.validate enforces on its own, so they hold even
// when the schema is bypassed with --skip-schema-validation.
func TestTemplateValidation(t *testing.T) {
	t.Parallel()
	digest := strings.Repeat("a", 64)
	tests := []struct {
		name    string
		values  string
		skip    bool
		wantErr string
	}{
		{"unpinned tag", "subscription:\n  enabled: true\n  image: registry.test:5000/x:latest", true, "pinned by sha256 digest"},
		{"empty image", "subscription:\n  enabled: true\n  image: \"\"", true, "pinned by sha256 digest"},
		{"no image", "subscription:\n  enabled: true", true, "pinned by sha256 digest"},
		{"63 character digest", "subscription:\n  enabled: true\n  image: registry.test:5000/x@sha256:" + digest[:63], true, "pinned by sha256 digest"},
		{"image with whitespace", "subscription:\n  enabled: true\n  image: \"a b@sha256:" + digest + "\"", true, "pinned by sha256 digest"},
		{"no repository", "subscription:\n  enabled: true\n  image: \"@sha256:" + digest + "\"", true, "pinned by sha256 digest"},
		{"model named like the subscription ModelConfig", "models:\n  claude-subscription:\n    provider: mock", false, "models.claude-subscription"},
		{"agent named like the subscription Agent", "agents:\n  subscription-probe:\n    harness: kagent\n    models:\n      - use: claude-opus-5-6\n    prompt:\n      text: hi", false, "agents.subscription-probe"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := []string{"-f", valuesFile(t, tt.values)}
			if tt.skip {
				args = append(args, "--skip-schema-validation")
			}
			res := helmTemplate(t, args...)
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
		})
	}

	t.Run("a pinned image still renders with the schema skipped", func(t *testing.T) {
		t.Parallel()
		got := renderOK(t, "--skip-schema-validation", "--set", "subscription.enabled=true", "--set-string", "subscription.image="+testImage)
		assert.Contains(t, got, testImage)
	})
	t.Run("an unpinned image is not checked while subscription is off", func(t *testing.T) {
		t.Parallel()
		renderOK(t, "--skip-schema-validation", "--set-string", "subscription.image=x:latest")
	})
}

func TestSubscriptionImageAccepted(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		image string
	}{
		{"registry with port", testImage},
		{"registry without port", "ghcr.io/example/claude-subscription@sha256:" + strings.Repeat("0123456789abcdef", 4)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out := renderOK(t, "--set", "subscription.enabled=true", "--set-string", "subscription.image="+tt.image)
			harness := named(t, parseDocs(t, out), "Harness", "claude-subscription")
			assert.Equal(t, tt.image, at(t, harness, "spec", "workload", "image"))
		})
	}
}

// The want* constants hold what the security claim pins, written out in full so a widened rule fails
// here.
const (
	wantControllerPolicy = `
podSelector:
  matchLabels:
    app.kubernetes.io/name: kagent
    app.kubernetes.io/component: controller
policyTypes: [Ingress]
ingress:
  - from:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: ate-system
        podSelector:
          matchLabels:
            app: atenet-egress
    ports:
      - protocol: TCP
        port: 8083
`
	wantGatewayPolicy = `
podSelector:
  matchLabels:
    gateway.networking.k8s.io/gateway-name: inference-gateway
policyTypes: [Ingress]
ingress:
  - from:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: ate-system
        podSelector:
          matchLabels:
            app: atenet-egress
    ports:
      - protocol: TCP
        port: 8080
`
	// wantGatewayPolicyFilter is the gateway policy once the orchestration filter may ask the decision
	// model: one more rule, from that pod only, on 8081 only. The 8080 rule is unchanged.
	wantGatewayPolicyFilter = `
podSelector:
  matchLabels:
    gateway.networking.k8s.io/gateway-name: inference-gateway
policyTypes: [Ingress]
ingress:
  - from:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: ate-system
        podSelector:
          matchLabels:
            app: atenet-egress
    ports:
      - protocol: TCP
        port: 8080
  - from:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: kagent
        podSelector:
          matchLabels:
            app.kubernetes.io/name: orchestration-filter
    ports:
      - protocol: TCP
        port: 8081
`
	wantMockPolicy = `
podSelector:
  matchLabels:
    app.kubernetes.io/name: mock-llm
policyTypes: [Ingress]
ingress:
  - from:
      - podSelector:
          matchLabels:
            gateway.networking.k8s.io/gateway-name: inference-gateway
    ports:
      - protocol: TCP
        port: 8080
`
	wantRoleRules = `
- apiGroups: [api.kagent.dev]
  resources: [agents]
  verbs: [get, list]
`
)

func mustParse(text string) any {
	var v any
	if err := yaml.Unmarshal([]byte(text), &v); err != nil {
		panic(err)
	}
	return v
}

func parseAny(t *testing.T, text string) any {
	t.Helper()
	var v any
	require.NoError(t, yaml.Unmarshal([]byte(text), &v))
	return v
}

var (
	clusterScoped = []string{
		"Namespace", "ClusterRole", "ClusterRoleBinding", "CustomResourceDefinition", "Node", "PersistentVolume",
		"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding", "MutatingAdmissionPolicy",
		"MutatingAdmissionPolicyBinding", "ValidatingWebhookConfiguration", "MutatingWebhookConfiguration",
	}
	wantRole = mustParse(wantRoleRules)
)

func find(docs []rendered, kind, name string) object {
	for _, d := range ofKind(docs, kind) {
		if str(d.obj, "metadata", "name") == name {
			return d.obj
		}
	}
	return nil
}

// securityViolations lists how the NetworkPolicies, Role and ServiceAccount differ from the claim
// that AGENTS.md "Controller authentication" rests on.
func securityViolations(docs []rendered, ns string, filterRule bool, ownWorkspace ...string) []string {
	var bad []string
	policies := ofKind(docs, "NetworkPolicy")
	var names []string
	for _, p := range policies {
		names = append(names, str(p.obj, "metadata", "name"))
	}
	sort.Strings(names)
	if !slices.Equal(names, []string{"agentgateway-controller", "inference-gateway", "kagent-controller", "kagent-database", "mock-llm"}) {
		bad = append(bad, fmt.Sprintf("NetworkPolicies are %v", names))
	}
	want := map[string]struct{ ns, spec string }{
		"kagent-controller": {"kagent", wantControllerPolicy},
		"inference-gateway": {ns, wantGatewayPolicy},
		"mock-llm":          {ns, wantMockPolicy},
	}
	if filterRule {
		want["inference-gateway"] = struct{ ns, spec string }{ns, wantGatewayPolicyFilter}
	}
	for name, w := range want {
		p := find(docs, "NetworkPolicy", name)
		if p == nil {
			continue
		}
		if str(p, "metadata", "namespace") != w.ns {
			bad = append(bad, name+" is in the wrong namespace")
		}
		if !reflect.DeepEqual(mustParse(w.spec), p["spec"]) {
			bad = append(bad, name+" spec differs from the pinned spec")
		}
	}
	for _, p := range policies {
		if hasKey(p.obj, "ipBlock") || emptySelector(p.obj) {
			bad = append(bad, str(p.obj, "metadata", "name")+" admits more than the named pods")
		}
		for _, s := range collectStrings(p.obj) {
			if strings.Contains(s, "0.0.0.0/0") {
				bad = append(bad, "0.0.0.0/0 in a policy")
			}
		}
	}

	role := find(docs, "Role", "drydock-orchestrator")
	switch {
	case role == nil:
		bad = append(bad, "Role drydock-orchestrator is missing")
	case str(role, "metadata", "namespace") != "kagent" || !reflect.DeepEqual(wantRole, role["rules"]):
		bad = append(bad, "Role differs from the pinned rules")
	}
	for _, r := range ofKind(docs, "Role") {
		for _, s := range collectStrings(r.obj["rules"]) {
			if strings.Contains(s, "*") {
				bad = append(bad, "wildcard in the Role "+str(r.obj, "metadata", "name"))
			}
		}
	}
	// The per-request creator's Role is checked, with its binding, by admissionViolations.
	if !slices.Equal(namesOf(docs, "Role"), []string{"drydock-orchestrator", creatorRole}) || len(ofKind(docs, "ClusterRoleBinding")) != 0 {
		bad = append(bad, "exactly the Roles drydock-orchestrator and "+creatorRole+" and no ClusterRoleBinding are expected")
	}
	bad = append(bad, admissionViolations(docs, false, ownWorkspace...)...)
	sas := ofKind(docs, "ServiceAccount")
	if len(sas) != 1 || str(sas[0].obj, "metadata", "name") != "drydock-orchestrator" || str(sas[0].obj, "metadata", "namespace") != "kagent" {
		bad = append(bad, "exactly one ServiceAccount drydock-orchestrator in kagent is expected")
	}
	return bad
}

// dropsAPIKey is the header policy of a Bedrock model while build is on: a build agent's identity token,
// which it sends in x-api-key, does not leave with the request.
var dropsAPIKey = object{"request": object{"remove": []any{"x-api-key"}}}

// bedrockViolations lists how a bedrock AgentgatewayModel differs from the fixture's expectations.
func bedrockViolations(model object, name, baseURL string, build bool) []string {
	var bad []string
	spec, _ := model["spec"].(object)
	if str(model, "spec", "provider") != "Bedrock" || str(model, "spec", "bedrock", "region") != fixtureRegion {
		bad = append(bad, name+" is not a bedrock model in the fixture region")
	}
	if str(model, "spec", "policies", "auth", "aws", "secretRef", "name") != bedrockSecretName {
		bad = append(bad, name+" does not read "+bedrockSecretName)
	}
	if got, _ := spec["baseURL"].(string); got != baseURL {
		bad = append(bad, fmt.Sprintf("%s baseURL is %q, want %q", name, got, baseURL))
	}
	if build {
		if got := at2(model, "spec", "policies", "headers"); !reflect.DeepEqual(dropsAPIKey, got) {
			bad = append(bad, fmt.Sprintf("%s headers are %v, want %v", name, got, dropsAPIKey))
		}
	} else if hasKey(model, "headers") {
		bad = append(bad, name+" sets headers: x-drydock-via marks the mock")
	}
	transformations, _ := at2(model, "spec", "policies", "transformations").([]any)
	if len(transformations) != 1 {
		return append(bad, fmt.Sprintf("%s has %d transformations, want 1", name, len(transformations)))
	}
	tr, _ := transformations[0].(object)
	if str(tr, "field") != "model" || str(tr, "expression") != `"`+fixtureModelID(name)+`"` {
		bad = append(bad, name+" does not rewrite model to its fixture ID")
	}
	return bad
}

// at2 walks maps like at but returns nil instead of failing.
func at2(doc any, path ...string) any {
	cur := doc
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[p]
	}
	return cur
}

// openrouterViolations lists how an openrouter AgentgatewayModel differs from what the profile and
// the fixed routing rules promise: the Secret, the baseURL (none, or the in-release mock), no mock
// marker, the one admitted request, and exactly the same six entries under both transformation lists.
func openrouterViolations(model object, name string, mock bool, ns string) []string {
	var bad []string
	spec, _ := model["spec"].(object)
	if str(model, "spec", "provider") != "Openrouter" {
		bad = append(bad, name+" is not an openrouter model")
	}
	if _, has := spec["bedrock"]; has {
		bad = append(bad, name+" carries bedrock settings")
	}
	wantURL := ""
	if mock {
		wantURL = openrouterMockURL(ns)
	}
	if got, _ := spec["baseURL"].(string); got != wantURL {
		bad = append(bad, fmt.Sprintf("%s baseURL is %q, want %q", name, got, wantURL))
	}
	if hasKey(model, "headers") {
		bad = append(bad, name+" sets headers: x-drydock-via marks the mock and must not reach OpenRouter")
	}
	policies, _ := at2(model, "spec", "policies").(object)
	if keys := slices.Sorted(maps.Keys(policies)); !slices.Equal(keys, []string{"auth", "authorization", "finalTransformations", "transformations"}) {
		bad = append(bad, fmt.Sprintf("%s policies are %v", name, keys))
	}
	if !reflect.DeepEqual(openrouterAuthorization, policies["authorization"]) {
		bad = append(bad, fmt.Sprintf("%s authorization is %v, want %v", name, policies["authorization"], openrouterAuthorization))
	}
	if !reflect.DeepEqual(object{"secretRef": object{"name": openrouterSecretName}}, policies["auth"]) {
		bad = append(bad, name+" does not read only "+openrouterSecretName)
	}
	facts := loadExampleFacts()
	// <model>.max is the model an agent at level max uses: the same object, plus the reasoning entry.
	base := strings.TrimSuffix(name, ".max")
	slug, ok := facts.slugs[base]
	if !ok {
		return append(bad, name+" has no slug in the example")
	}
	want := openrouterEntries(slug, facts.hosts)
	if base != name {
		want = append(want, maxReasoningEntry())
	}
	for _, list := range []string{"transformations", "finalTransformations"} {
		if !reflect.DeepEqual(want, policies[list]) {
			bad = append(bad, fmt.Sprintf("%s %s are %v, want %v", name, list, policies[list], want))
		}
	}
	return bad
}

// sampleViolations lists how the sample agent differs from the model the case promises.
func sampleViolations(docs []rendered, c renderCase) []string {
	agent := find(docs, "Agent", "sample")
	if agent == nil {
		return []string{"Agent sample is missing"}
	}
	if got := str(agent, "spec", "template", "ref", "name"); got != "sample" {
		return []string{fmt.Sprintf("Agent sample references template %q, want sample", got)}
	}
	definition := find(docs, "AgentTemplate", "sample")
	if definition == nil {
		return []string{"AgentTemplate sample is missing"}
	}
	if got := str(definition, "spec", "modelConfig", "name"); got != c.sampleModel() {
		return []string{fmt.Sprintf("AgentTemplate sample uses %q, want %q", got, c.sampleModel())}
	}
	return nil
}

// joinKeys yields every key of both maps, for a set of names.
func joinKeys(a, b map[string]string) func(yield func(string, struct{}) bool) {
	return func(yield func(string, struct{}) bool) {
		for _, m := range []map[string]string{a, b} {
			for k := range m {
				if !yield(k, struct{}{}) {
					return
				}
			}
		}
	}
}

// decisionViolations lists how a decision model's AgentgatewayModel differs from the pinned shape: on
// the decisions listener only, provider Custom with the Decisions format, one admitted request, and for
// OpenRouter the Secret, the baseURL and the same six entries under both transformation lists.
func decisionViolations(model object, name, kind string, mock bool, ns string) []string {
	var bad []string
	spec, _ := model["spec"].(object)
	if str(model, "spec", "provider") != "Custom" {
		bad = append(bad, name+" is not a Custom model")
	}
	wantRefs := []any{object{"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": "inference-gateway", "sectionName": "decisions"}}
	if !reflect.DeepEqual(wantRefs, spec["parentRefs"]) {
		bad = append(bad, fmt.Sprintf("%s parentRefs are %v, want only the decisions listener", name, spec["parentRefs"]))
	}
	if !reflect.DeepEqual(object{"formats": []any{object{"type": "Decisions"}}}, spec["custom"]) {
		bad = append(bad, fmt.Sprintf("%s custom is %v, want only the Decisions format", name, spec["custom"]))
	}
	if _, has := spec["bedrock"]; has {
		bad = append(bad, name+" carries bedrock settings")
	}
	policies, _ := spec["policies"].(object)
	if !reflect.DeepEqual(decisionsAuthorization, policies["authorization"]) {
		bad = append(bad, fmt.Sprintf("%s authorization is %v, want %v", name, policies["authorization"], decisionsAuthorization))
	}
	switch kind {
	case "mock":
		if got, _ := spec["baseURL"].(string); got != "http://mock-llm."+ns+".svc.cluster.local:8080/v1" {
			bad = append(bad, fmt.Sprintf("%s baseURL is %q, want the mock", name, got))
		}
		if keys := slices.Sorted(maps.Keys(policies)); !slices.Equal(keys, []string{"authorization", "headers"}) {
			bad = append(bad, fmt.Sprintf("%s policies are %v", name, keys))
		}
		if !reflect.DeepEqual(object{"request": object{"set": []any{object{"name": "x-drydock-via", "value": "agentgateway"}}}}, policies["headers"]) {
			bad = append(bad, name+" does not mark the mock with x-drydock-via")
		}
	case "openrouter":
		wantURL := "https://openrouter.ai/api/v1"
		if mock {
			wantURL = openrouterMockURL(ns)
		}
		if got, _ := spec["baseURL"].(string); got != wantURL {
			bad = append(bad, fmt.Sprintf("%s baseURL is %q, want %q", name, got, wantURL))
		}
		if hasKey(model, "headers") {
			bad = append(bad, name+" sets headers: x-drydock-via marks the mock and must not reach OpenRouter")
		}
		if keys := slices.Sorted(maps.Keys(policies)); !slices.Equal(keys, []string{"auth", "authorization", "finalTransformations", "transformations"}) {
			bad = append(bad, fmt.Sprintf("%s policies are %v", name, keys))
		}
		if !reflect.DeepEqual(object{"secretRef": object{"name": openrouterSecretName}}, policies["auth"]) {
			bad = append(bad, name+" does not read only "+openrouterSecretName)
		}
		facts := loadExampleFacts()
		slug, ok := facts.slugs[name]
		if !ok {
			return append(bad, name+" has no slug in the example")
		}
		want := openrouterEntries(slug, facts.hosts)
		for _, list := range []string{"transformations", "finalTransformations"} {
			if !reflect.DeepEqual(want, policies[list]) {
				bad = append(bad, fmt.Sprintf("%s %s are %v, want %v", name, list, policies[list], want))
			}
		}
	default:
		bad = append(bad, name+" has an unknown provider type "+kind)
	}
	return bad
}

// wantMockFormats and wantMockBuildHeaders are a mock model while build is on: a build agent sends
// Anthropic Messages, and its identity token in x-api-key is dropped.
var (
	wantMockFormats      = object{"formats": []any{object{"type": "Completions"}, object{"type": "Messages"}}}
	wantMockBuildHeaders = object{"request": object{
		"set":    []any{object{"name": "x-drydock-via", "value": "agentgateway"}},
		"remove": []any{"x-api-key"},
	}}
)

// buildModelConfigSpec is the whole spec of a build agent's ModelConfig: the model, the gateway's origin and
// an identity token for it, and no key.
func buildModelConfigSpec(model, ns string) object {
	origin := "http://inference-gateway." + ns + ".svc.cluster.local:8080"
	return object{
		"provider": "Anthropic", "model": model,
		"anthropic": object{"baseUrl": origin},
		"actorJwt":  object{"audiences": []any{origin}},
	}
}

// modelViolations lists how the AgentgatewayModels and ModelConfigs differ from the case.
func modelViolations(docs []rendered, c renderCase, ns string) []string {
	var bad []string
	url := "http://inference-gateway." + ns + ".svc.cluster.local:8080/v1"
	var models, configs, builds []string
	for _, m := range ofKind(docs, "AgentgatewayModel") {
		name := str(m.obj, "metadata", "name")
		models = append(models, name)
		if str(m.obj, "metadata", "namespace") != ns {
			bad = append(bad, name+" is not in the release namespace")
		}
		spec, _ := m.obj["spec"].(object)
		if kind, ok := c.decisionModels[name]; ok {
			bad = append(bad, decisionViolations(m.obj, name, kind, c.openrouterMock, ns)...)
			continue
		}
		provider := c.models[name]
		if base, level := personaLevel(name); level == "max" && slices.Contains(c.levels, name) {
			provider = c.models[base]
		}
		switch provider {
		case "mock":
			wantProvider := "OpenAI"
			if c.build {
				wantProvider = "Custom"
				if !reflect.DeepEqual(wantMockFormats, at2(m.obj, "spec", "custom")) ||
					!reflect.DeepEqual(wantMockBuildHeaders, at2(m.obj, "spec", "policies", "headers")) {
					bad = append(bad, name+" does not take both formats and drop x-api-key")
				}
			} else if _, has := spec["custom"]; has {
				bad = append(bad, name+" sets custom formats while build is off")
			}
			if str(m.obj, "spec", "provider") != wantProvider ||
				str(m.obj, "spec", "baseURL") != "http://mock-llm."+ns+".svc.cluster.local:8080/v1" ||
				hasKey(m.obj, "secretRef") {
				bad = append(bad, name+" is not a mock model")
			}
		case "anthropic":
			if str(m.obj, "spec", "provider") != "Anthropic" ||
				str(m.obj, "spec", "policies", "auth", "secretRef", "name") != "anthropic-api-key" ||
				spec["baseURL"] != nil {
				bad = append(bad, name+" is not an anthropic model")
			}
		case "bedrock":
			bad = append(bad, bedrockViolations(m.obj, name, c.bedrockURL, c.build)...)
		case "openrouter":
			bad = append(bad, openrouterViolations(m.obj, name, c.openrouterMock, ns)...)
		case "selfhosted":
			bad = append(bad, selfHostedViolations(m.obj, name)...)
		default:
			bad = append(bad, "unexpected model "+name)
		}
		switch provider {
		case "anthropic", "bedrock":
			if got := at2(m.obj, "spec", "policies", "authorization"); !reflect.DeepEqual(claudeAuthorization, got) {
				bad = append(bad, fmt.Sprintf("%s authorization is %v, want %v", name, got, claudeAuthorization))
			}
		case "mock":
			if hasKey(m.obj, "authorization") {
				bad = append(bad, name+" has an authorization policy: a mock model holds no credential to guard")
			}
		}
	}
	for _, m := range ofKind(docs, "ModelConfig") {
		name := str(m.obj, "metadata", "name")
		if name == "claude-subscription" {
			continue
		}
		if model, found := strings.CutSuffix(name, ".build"); found {
			builds = append(builds, name)
			if spec, _ := m.obj["spec"].(object); str(m.obj, "metadata", "namespace") != "kagent" || !reflect.DeepEqual(spec, buildModelConfigSpec(model, ns)) {
				bad = append(bad, fmt.Sprintf("ModelConfig %s spec is %v, want %v", name, spec, buildModelConfigSpec(model, ns)))
			}
			continue
		}
		configs = append(configs, name)
		model, effort := name, c.wantEffort(name)
		if base, level := personaLevel(name); slices.Contains(c.levels, name) {
			// kagent has no max, so that ModelConfig names the gateway model that sets it.
			if level == "max" {
				effort = ""
			} else {
				model, effort = base, level
			}
		}
		if str(m.obj, "metadata", "namespace") != "kagent" || str(m.obj, "spec", "model") != model ||
			str(m.obj, "spec", "openAI", "baseUrl") != url {
			bad = append(bad, "ModelConfig "+name+" does not point at the gateway in the release namespace")
		}
		wantOpenAI := object{"baseUrl": url}
		if effort != "" {
			wantOpenAI["reasoningEffort"] = effort
		}
		// A level ModelConfig carries its model's limit, max included, whatever model it names.
		limited := name
		if slices.Contains(c.levels, name) {
			limited, _ = personaLevel(name)
		}
		if limit := outputLimit(limited); limit != 0 {
			wantOpenAI["maxTokens"] = limit
		}
		wantSpec := object{"provider": "OpenAI", "model": model, "openAI": wantOpenAI}
		if spec, _ := m.obj["spec"].(object); !reflect.DeepEqual(spec, wantSpec) {
			bad = append(bad, fmt.Sprintf("ModelConfig %s spec is %v, want %v", name, spec, wantSpec))
		}
	}
	var wantBuilds []string
	if c.build {
		wantBuilds = []string{"claude-sonnet-5-5.build"}
	}
	if !slices.Equal(builds, wantBuilds) {
		bad = append(bad, fmt.Sprintf("build ModelConfigs %v differ from %v", builds, wantBuilds))
	}
	sort.Strings(models)
	sort.Strings(configs)
	want := slices.Sorted(slices.Values(slices.Concat(slices.Collect(maps.Keys(c.models)), c.levels)))
	wantModels := slices.Collect(maps.Keys(maps.Collect(joinKeys(c.models, c.decisionModels))))
	for _, name := range c.levels {
		if _, level := personaLevel(name); level == "max" {
			wantModels = append(wantModels, name)
		}
	}
	sort.Strings(wantModels)
	if !slices.Equal(models, wantModels) || !slices.Equal(configs, want) {
		bad = append(bad, fmt.Sprintf("models %v and ModelConfigs %v differ from %v and %v (a decision model has no ModelConfig)", models, configs, wantModels, want))
	}
	return bad
}

// clusterPolicyObject reports whether d is one of the two cluster-wide admission policies or their bindings,
// from their own template. TestClusterPolicies pins what each holds.
func clusterPolicyObject(d rendered) bool {
	const api = "admissionregistration.k8s.io/v1|"
	return d.source == clusterPoliciesSource && slices.Contains([]string{
		api + "ValidatingAdmissionPolicy||" + ownerNamesPolicy,
		api + "ValidatingAdmissionPolicyBinding||" + ownerNamesPolicy,
		api + "ValidatingAdmissionPolicy||" + proxyDeniedPolicy,
		api + "ValidatingAdmissionPolicyBinding||" + proxyDeniedPolicy,
	}, identity(d.obj))
}

// controllerIngressObject reports whether d is the NetworkPolicy of the agentgateway controller, the one
// object the chart puts in that controller's namespace.
func controllerIngressObject(d rendered) bool {
	return d.source == controllerIngressSource &&
		identity(d.obj) == platformPolicyAPIVersion+"|NetworkPolicy|agentgateway-system|"+controllerIngressPolicy
}

// releaseNamespaceViolations lists the objects that did not follow the release into namespace ns, other than
// those that have a namespace of their own or none.
func releaseNamespaceViolations(docs []rendered, ns string) []string {
	var bad []string
	for _, d := range docs {
		namespace := str(d.obj, "metadata", "namespace")
		if namespace != ns && namespace != "kagent" &&
			!admissionObject(d) && !clusterPolicyObject(d) && !controllerIngressObject(d) {
			bad = append(bad, identity(d.obj))
		}
	}
	return bad
}

// scopeViolations lists Secrets, cluster-scoped objects, stray namespaces and objects that appear
// when they should not.
func scopeViolations(docs []rendered, c renderCase, ns string) []string {
	var bad []string
	var subscription, build []string
	for _, d := range docs {
		id := identity(d.obj)
		kind := str(d.obj, "kind")
		if kind == "Secret" {
			bad = append(bad, "Secret "+id)
		}
		// The exceptions, from the security templates: the admission policies and their bindings are
		// cluster-scoped, and one NetworkPolicy is in the agentgateway controller's namespace.
		policy := admissionObject(d) || clusterPolicyObject(d)
		if slices.Contains(clusterScoped, kind) && !policy {
			bad = append(bad, "cluster-scoped "+id)
		}
		if namespace := str(d.obj, "metadata", "namespace"); namespace != ns && namespace != "kagent" && !policy && !controllerIngressObject(d) {
			bad = append(bad, "namespace "+namespace+" in "+id)
		}
		if strings.HasPrefix(d.source, "drydock/templates/subscription/") {
			subscription = append(subscription, kind)
		}
		if strings.HasPrefix(d.source, "drydock/templates/build/") {
			build = append(build, kind)
		}
	}
	sort.Strings(build)
	wantBuild := []string(nil)
	if c.build {
		wantBuild = []string{"EgressPolicy", "Harness", "ModelConfig"}
	}
	if !slices.Equal(build, wantBuild) {
		bad = append(bad, fmt.Sprintf("build objects %v, want %v", build, wantBuild))
	}
	if got, want := len(ofKind(docs, "Deployment")), map[bool]int{true: 1, false: 0}[c.usesMock()]; got != want {
		bad = append(bad, fmt.Sprintf("%d Deployments, want %d", got, want))
	}
	if got, want := len(ofKind(docs, "Service")), map[bool]int{true: 1, false: 0}[c.usesMock()]; got != want {
		bad = append(bad, fmt.Sprintf("%d Services, want %d", got, want))
	}
	sort.Strings(subscription)
	wantSub := []string(nil)
	if c.subscription {
		wantSub = []string{"Agent", "EgressPolicy", "Harness", "ModelConfig"}
	}
	if !slices.Equal(subscription, wantSub) {
		bad = append(bad, fmt.Sprintf("subscription objects %v, want %v", subscription, wantSub))
	}
	return bad
}

// gatewayListener is a listener of the inference Gateway, written out here and not taken from the
// template: both listeners admit the same route kinds from the release namespace.
func gatewayListener(name string, port int) object {
	return object{
		"name": name, "protocol": "HTTP", "port": float64(port),
		"allowedRoutes": object{
			"namespaces": object{"from": "Same"},
			"kinds": []any{
				object{"group": "agentgateway.dev", "kind": "AgentgatewayModel"},
				object{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute"},
			},
		},
	}
}

// catalogName is the ConfigMap that overlays the pinned gateway's model catalog.
const catalogName = "inference-model-catalog"

// catalogTags is what the overlay must tag an ID of each shipped model, written out here and not taken from the
// template: the thinking tags that the pinned gateway's own catalog gives that model.
var catalogTags = map[string][]any{
	"claude-opus-5-6":   {"adaptive_thinking", "always_on_thinking"},
	"claude-sonnet-5-5": {"adaptive_thinking", "between_tools_thinking"},
	"claude-haiku-5-5":  {"adaptive_thinking"},
}

// catalog is the overlay the case must render: the bedrock id of claude-opus-5-6, which names its model, under
// its catalog provider. It is nil when bedrock does not serve that name. The pinned gateway's catalog already
// has the name that the anthropic provider sends.
func (c renderCase) catalog() map[string]string {
	if c.models["claude-opus-5-6"] == "bedrock" {
		return map[string]string{"aws.bedrock": fixtureModelID("claude-opus-5-6")}
	}
	return nil
}

// catalogViolations lists how the catalog ConfigMap differs from the case's overlay, which tags an Opus ID.
func catalogViolations(docs []rendered, ns string, catalog map[string]string) []string {
	maps := ofKind(docs, "ConfigMap")
	if catalog == nil {
		if len(maps) != 0 {
			return []string{fmt.Sprintf("expected no ConfigMap, got %d", len(maps))}
		}
		return nil
	}
	if len(maps) != 1 {
		return []string{fmt.Sprintf("expected 1 ConfigMap, got %d", len(maps))}
	}
	cm := maps[0].obj
	if !reflect.DeepEqual(object{"name": catalogName, "namespace": ns}, cm["metadata"]) {
		return []string{"the catalog ConfigMap metadata must contain only its name and the release namespace"}
	}
	providers := object{}
	for provider, id := range catalog {
		providers[provider] = object{"models": object{id: object{"tags": catalogTags["claude-opus-5-6"]}}}
	}
	data, _ := cm["data"].(object)
	var got object
	if len(data) != 1 || json.Unmarshal([]byte(str(data, "catalog.json")), &got) != nil ||
		!reflect.DeepEqual(object{"providers": providers}, got) {
		return []string{fmt.Sprintf("catalog ConfigMap data is %v, want only catalog.json tagging %v", data, catalog)}
	}
	return nil
}

// gatewayViolations lists how the inference Gateway and its one AgentgatewayParameters differ from the
// hardened contract: digest-pinned proxy, ClusterIP Service, PSA restricted, no extra metadata or
// addresses. It also checks the listeners: `decisions` is expected only when a decision model is
// declared. catalogID names the upstream id the model catalog overlay must tag, keyed by catalog
// provider; nil means no overlay at all: no ConfigMap and no modelCatalog field.
func gatewayViolations(t testing.TB, docs []rendered, ns string, decisions bool, catalog map[string]string) []string {
	t.Helper()
	var bad []string
	var paramsList []object
	for _, d := range ofKind(docs, "AgentgatewayParameters") {
		if str(d.obj, "metadata", "name") == "inference-gateway" || str(d.obj, "metadata", "namespace") == ns {
			paramsList = append(paramsList, d.obj)
		}
	}
	if len(paramsList) != 1 {
		bad = append(bad, fmt.Sprintf("expected 1 inference AgentgatewayParameters, got %d", len(paramsList)))
	} else {
		params := paramsList[0]
		if str(params, "apiVersion") != "agentgateway.dev/v1alpha1" {
			bad = append(bad, "AgentgatewayParameters inference-gateway has unexpected apiVersion "+str(params, "apiVersion"))
		}
		wantMeta := object{"name": "inference-gateway", "namespace": ns}
		if !reflect.DeepEqual(wantMeta, params["metadata"]) {
			bad = append(bad, "AgentgatewayParameters inference-gateway metadata must contain only name and release namespace")
		}
		bad = append(bad, gatewayHardeningViolations(t, params, "AgentgatewayParameters inference-gateway")...)
		wantSpec := object{
			"image":      wantGatewayImage(t),
			"service":    object{"spec": object{"type": "ClusterIP"}},
			"deployment": wantGatewayDeployment(),
			"resources":  wantGatewayResources(),
			// The text access log prints request values as they are, so a line break in one adds a line.
			"logging": object{"format": "json"},
		}
		if catalog != nil {
			wantSpec["modelCatalog"] = object{"sources": []any{
				object{"configMap": object{"name": catalogName, "key": "catalog.json"}},
			}}
		}
		if !reflect.DeepEqual(wantSpec, params["spec"]) {
			bad = append(bad, "AgentgatewayParameters inference-gateway spec must set only the pinned image, limits, ClusterIP service, PSA restricted deployment, the JSON access log and the model catalog overlay")
		}
	}

	var gwList []object
	for _, d := range ofKind(docs, "Gateway") {
		if str(d.obj, "metadata", "name") == "inference-gateway" || str(d.obj, "metadata", "namespace") == ns {
			gwList = append(gwList, d.obj)
		}
	}
	if len(gwList) != 1 {
		bad = append(bad, fmt.Sprintf("expected 1 inference Gateway, got %d", len(gwList)))
	} else {
		gw := gwList[0]
		if str(gw, "apiVersion") != "gateway.networking.k8s.io/v1" {
			bad = append(bad, "Gateway inference-gateway has unexpected apiVersion "+str(gw, "apiVersion"))
		}
		wantMeta := object{"name": "inference-gateway", "namespace": ns}
		if !reflect.DeepEqual(wantMeta, gw["metadata"]) {
			bad = append(bad, "Gateway inference-gateway metadata must contain only name and release namespace")
		}
		wantInfra := object{
			"parametersRef": object{
				"group": "agentgateway.dev",
				"kind":  "AgentgatewayParameters",
				"name":  "inference-gateway",
			},
		}
		if !reflect.DeepEqual(wantInfra, at2(gw, "spec", "infrastructure")) {
			bad = append(bad, "Gateway inference-gateway spec.infrastructure must contain only parametersRef to AgentgatewayParameters inference-gateway")
		}
		if spec, ok := gw["spec"].(object); ok {
			if _, has := spec["addresses"]; has {
				bad = append(bad, "Gateway inference-gateway must not set spec.addresses")
			}
		}
		wantListeners := []any{gatewayListener("http", 8080)}
		if decisions {
			wantListeners = append(wantListeners, gatewayListener("decisions", 8081))
		}
		if !reflect.DeepEqual(wantListeners, at2(gw, "spec", "listeners")) {
			bad = append(bad, fmt.Sprintf("Gateway inference-gateway listeners are %v, want %v", at2(gw, "spec", "listeners"), wantListeners))
		}
	}
	return bad
}

func violations(t testing.TB, docs []rendered, c renderCase, ns string) []string {
	t.Helper()
	var bad []string
	bad = append(bad, securityViolations(docs, ns, c.filterRule, c.ownWorkspace...)...)
	bad = append(bad, gatewayViolations(t, docs, ns, len(c.decisionModels) > 0, c.catalog())...)
	bad = append(bad, catalogViolations(docs, ns, c.catalog())...)
	bad = append(bad, modelViolations(docs, c, ns)...)
	bad = append(bad, sampleViolations(docs, c)...)
	bad = append(bad, scopeViolations(docs, c, ns)...)
	return bad
}

func TestInvariants(t *testing.T) {
	t.Parallel()
	for _, c := range cases() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			docs := parseDocs(t, renderOK(t, c.args()...))
			require.Len(t, docs, c.objects)
			assert.Empty(t, violations(t, docs, c, releaseNS))
		})
	}
}

// clone deep-copies docs through YAML so one mutation cannot leak into the next case.
func clone(t *testing.T, docs []rendered) []rendered {
	t.Helper()
	var out []rendered
	for _, d := range docs {
		data, err := yaml.Marshal(d.obj)
		require.NoError(t, err)
		var obj object
		require.NoError(t, yaml.Unmarshal(data, &obj))
		out = append(out, rendered{source: d.source, obj: obj})
	}
	return out
}

// effortOverride is a level no case sets, for a test that gives a ModelConfig a level of its own.
const effortOverride = "low"

// modelWithEffort is the first model of the case, by name, that carries a level.
func modelWithEffort(t testing.TB, c renderCase) string {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(c.models)) {
		if c.wantEffort(name) != "" {
			return name
		}
	}
	require.FailNow(t, "no model of the case carries a level")
	return ""
}

// modelWithoutEffort is the first model of the case, by name, that carries no level.
func modelWithoutEffort(t testing.TB, c renderCase) string {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(c.models)) {
		if c.wantEffort(name) == "" {
			return name
		}
	}
	require.FailNow(t, "every model of the case carries a level")
	return ""
}

// setEffort gives the named ModelConfig the level, or removes its level when the level is empty.
func setEffort(docs []rendered, model, effort string) {
	openAI, _ := at2(find(docs, "ModelConfig", model), "spec", "openAI").(object)
	if effort == "" {
		delete(openAI, "reasoningEffort")
		return
	}
	openAI["reasoningEffort"] = effort
}

func TestInvariantsDetectViolations(t *testing.T) {
	t.Parallel()
	// The case with a level on Sonnet, so a mutation can remove it and another can add one elsewhere.
	c := caseNamed(t, "mock-reasoning-effort")
	good := parseDocs(t, renderOK(t, c.args()...))
	require.Len(t, good, c.objects)
	require.Empty(t, violations(t, good, c, releaseNS))

	drop := func(kind, name string) func([]rendered) []rendered {
		return func(docs []rendered) []rendered {
			return slices.DeleteFunc(docs, func(d rendered) bool {
				return str(d.obj, "kind") == kind && str(d.obj, "metadata", "name") == name
			})
		}
	}
	leveled, plain := modelWithEffort(t, c), modelWithoutEffort(t, c)
	tests := []struct {
		name   string
		mutate func(docs []rendered) []rendered
	}{
		{"a Secret appears", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{"kind": "Secret", "metadata": object{"name": "x", "namespace": "kagent"}}})
		}},
		{"a policy is dropped", drop("NetworkPolicy", "mock-llm")},
		{"the controller admits the UI again", func(docs []rendered) []rendered {
			ingress, _ := at2(find(docs, "NetworkPolicy", "kagent-controller"), "spec", "ingress").([]any)
			rule, _ := ingress[0].(object)
			from, _ := rule["from"].([]any)
			rule["from"] = append(from, mustParse(`{podSelector: {matchLabels: {app.kubernetes.io/component: ui}}}`))
			return docs
		}},
		{"the UI policy returns", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{
				"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
				"metadata": object{"name": "kagent-ui", "namespace": "kagent"},
				"spec":     object{"podSelector": object{}, "policyTypes": []any{"Ingress"}, "ingress": []any{}},
			}})
		}},
		{"the Role is dropped", drop("Role", "drydock-orchestrator")},
		{"the mock Deployment is dropped", drop("Deployment", "mock-llm")},
		{"a policy admits every pod", func(docs []rendered) []rendered {
			find(docs, "NetworkPolicy", "kagent-controller")["spec"] = object{"podSelector": object{}, "ingress": []any{}}
			return docs
		}},
		{"a policy gains an ipBlock", func(docs []rendered) []rendered {
			spec, _ := find(docs, "NetworkPolicy", "mock-llm")["spec"].(object)
			spec["ingress"] = []any{object{"from": []any{object{"ipBlock": object{"cidr": "0.0.0.0/0"}}}}}
			return docs
		}},
		{"the Role gains a wildcard", func(docs []rendered) []rendered {
			find(docs, "Role", "drydock-orchestrator")["rules"] = []any{object{"apiGroups": []any{"*"}, "resources": []any{"*"}, "verbs": []any{"*"}}}
			return docs
		}},
		{"a RoleBinding appears", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{"kind": "RoleBinding", "metadata": object{"name": "x", "namespace": "kagent"}}})
		}},
		{"the per-request creator is bound without the filter", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{"kind": "RoleBinding", "metadata": object{"name": creatorRole, "namespace": "kagent"}}})
		}},
		{"a third Role appears", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{"kind": "Role", "metadata": object{"name": "x", "namespace": "kagent"}}})
		}},
		{"the per-request admission policy is dropped", drop("ValidatingAdmissionPolicy", perRequestPolicy)},
		{"the Agent quota is dropped", drop("ResourceQuota", agentQuota)},
		{"a webhook configuration appears", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{"kind": "ValidatingWebhookConfiguration", "metadata": object{"name": "x"}}})
		}},
		{"an admission policy of the pinned name comes from another template", func(docs []rendered) []rendered {
			for i := range docs {
				if str(docs[i].obj, "kind") == "ValidatingAdmissionPolicyBinding" {
					docs[i].source = "drydock/templates/kagent/agents.yaml"
				}
			}
			return docs
		}},
		{"a namespace object appears", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{"kind": "Namespace", "metadata": object{"name": releaseNS}}})
		}},
		{"an object lands in a third namespace", func(docs []rendered) []rendered {
			find(docs, "Gateway", "inference-gateway")["metadata"] = object{"name": "inference-gateway", "namespace": "other"}
			return docs
		}},
		{"a ModelConfig points elsewhere", func(docs []rendered) []rendered {
			spec, _ := find(docs, "ModelConfig", "claude-opus-5-6")["spec"].(object)
			spec["openAI"] = object{"baseUrl": "http://elsewhere:8080/v1"}
			return docs
		}},
		{"a ModelConfig without a level gains one", func(docs []rendered) []rendered {
			setEffort(docs, plain, effortOverride)
			return docs
		}},
		{"a ModelConfig loses its level", func(docs []rendered) []rendered {
			setEffort(docs, leveled, "")
			return docs
		}},
		{"a ModelConfig carries another level than the case's", func(docs []rendered) []rendered {
			setEffort(docs, leveled, effortOverride)
			return docs
		}},
		{"a ModelConfig loses its output limit", func(docs []rendered) []rendered {
			openAI, _ := at2(find(docs, "ModelConfig", "claude-opus-5-6"), "spec", "openAI").(object)
			delete(openAI, "maxTokens")
			return docs
		}},
		{"a ModelConfig carries another output limit", func(docs []rendered) []rendered {
			openAI, _ := at2(find(docs, "ModelConfig", "claude-opus-5-6"), "spec", "openAI").(object)
			openAI["maxTokens"] = float64(4096)
			return docs
		}},
		{"a model is on the wrong provider", func(docs []rendered) []rendered {
			spec, _ := find(docs, "AgentgatewayModel", "claude-opus-5-6")["spec"].(object)
			spec["provider"] = "Anthropic"
			return docs
		}},
		{"the sample agent moves to another model", func(docs []rendered) []rendered {
			spec, _ := find(docs, "AgentTemplate", "sample")["spec"].(object)
			spec["modelConfig"] = object{"name": "claude-haiku-5-5"}
			return docs
		}},
		{"the sample agent references another template", func(docs []rendered) []rendered {
			ref, _ := at2(find(docs, "Agent", "sample"), "spec", "template", "ref").(object)
			ref["name"] = "other"
			return docs
		}},
		{"the sample agent is dropped", drop("Agent", "sample")},
		{"the sample template is dropped", drop("AgentTemplate", "sample")},
		{"a model appears that the case does not list", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{
				"apiVersion": "agentgateway.dev/v1alpha1", "kind": "AgentgatewayModel",
				"metadata": object{"name": "extra", "namespace": releaseNS},
				"spec":     object{"provider": "OpenAI"},
			}})
		}},
		{"a subscription object appears while disabled", func(docs []rendered) []rendered {
			return append(docs, rendered{source: "drydock/templates/subscription/agent.yaml", obj: object{"kind": "Agent", "metadata": object{"name": "x", "namespace": "kagent"}}})
		}},
		{"AgentgatewayParameters inference-gateway is dropped", drop("AgentgatewayParameters", "inference-gateway")},
		{"AgentgatewayParameters changes ClusterIP to LoadBalancer", func(docs []rendered) []rendered {
			svcSpec, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "service", "spec").(object)
			svcSpec["type"] = "LoadBalancer"
			return docs
		}},
		{"Gateway inference-gateway drops parametersRef", func(docs []rendered) []rendered {
			spec, _ := find(docs, "Gateway", "inference-gateway")["spec"].(object)
			delete(spec, "infrastructure")
			return docs
		}},
		{"Gateway inference-gateway alters parametersRef", func(docs []rendered) []rendered {
			ref, _ := at2(find(docs, "Gateway", "inference-gateway"), "spec", "infrastructure", "parametersRef").(object)
			ref["name"] = "other"
			return docs
		}},
		{"AgentgatewayParameters gains a label", func(docs []rendered) []rendered {
			meta, _ := find(docs, "AgentgatewayParameters", "inference-gateway")["metadata"].(object)
			meta["labels"] = object{"app": "inference"}
			return docs
		}},
		{"AgentgatewayParameters gains an annotation", func(docs []rendered) []rendered {
			meta, _ := find(docs, "AgentgatewayParameters", "inference-gateway")["metadata"].(object)
			meta["annotations"] = object{"example.test/key": "val"}
			return docs
		}},
		{"duplicate AgentgatewayParameters inference-gateway", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{
				"apiVersion": "agentgateway.dev/v1alpha1",
				"kind":       "AgentgatewayParameters",
				"metadata":   object{"name": "inference-gateway", "namespace": releaseNS},
				"spec":       object{"service": object{"spec": object{"type": "LoadBalancer"}}},
			}})
		}},
		{"duplicate Gateway inference-gateway", func(docs []rendered) []rendered {
			return append(docs, rendered{obj: object{
				"apiVersion": "gateway.networking.k8s.io/v1",
				"kind":       "Gateway",
				"metadata":   object{"name": "inference-gateway", "namespace": releaseNS},
				"spec":       object{"gatewayClassName": "agentgateway"},
			}})
		}},
		{"AgentgatewayParameters has wrong apiVersion", func(docs []rendered) []rendered {
			find(docs, "AgentgatewayParameters", "inference-gateway")["apiVersion"] = "agentgateway.dev/v1beta1"
			return docs
		}},
		{"AgentgatewayParameters moves to kagent namespace", func(docs []rendered) []rendered {
			meta, _ := find(docs, "AgentgatewayParameters", "inference-gateway")["metadata"].(object)
			meta["namespace"] = "kagent"
			return docs
		}},
		{"AgentgatewayParameters sets externalIPs", func(docs []rendered) []rendered {
			svcSpec, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "service", "spec").(object)
			svcSpec["externalIPs"] = []any{"203.0.113.10"}
			return docs
		}},
		{"AgentgatewayParameters drops image digest", func(docs []rendered) []rendered {
			img, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "image").(object)
			delete(img, "digest")
			return docs
		}},
		{"AgentgatewayParameters sets pullPolicy Always", func(docs []rendered) []rendered {
			img, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "image").(object)
			img["pullPolicy"] = "Always"
			return docs
		}},
		{"AgentgatewayParameters weakens pod seccompProfile", func(docs []rendered) []rendered {
			sec, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "deployment", "spec", "template", "spec", "securityContext").(object)
			sec["seccompProfile"] = object{"type": "Unconfined"}
			return docs
		}},
		{"AgentgatewayParameters allows container privilege escalation", func(docs []rendered) []rendered {
			containers, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "deployment", "spec", "template", "spec", "containers").([]any)
			c, _ := containers[0].(object)
			c["securityContext"].(object)["allowPrivilegeEscalation"] = true
			return docs
		}},
		{"AgentgatewayParameters disables readOnlyRootFilesystem", func(docs []rendered) []rendered {
			containers, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "deployment", "spec", "template", "spec", "containers").([]any)
			c, _ := containers[0].(object)
			c["securityContext"].(object)["readOnlyRootFilesystem"] = false
			return docs
		}},
		{"AgentgatewayParameters drops capabilities.drop ALL", func(docs []rendered) []rendered {
			containers, _ := at2(find(docs, "AgentgatewayParameters", "inference-gateway"), "spec", "deployment", "spec", "template", "spec", "containers").([]any)
			c, _ := containers[0].(object)
			c["securityContext"].(object)["capabilities"] = object{"drop": []any{}}
			return docs
		}},
		{"AgentgatewayParameters drops the logging format", func(docs []rendered) []rendered {
			spec, _ := find(docs, "AgentgatewayParameters", "inference-gateway")["spec"].(object)
			delete(spec, "logging")
			return docs
		}},
		{"AgentgatewayParameters logs as text", func(docs []rendered) []rendered {
			spec, _ := find(docs, "AgentgatewayParameters", "inference-gateway")["spec"].(object)
			spec["logging"] = object{"format": "text"}
			return docs
		}},
		{"Gateway inference-gateway is dropped", drop("Gateway", "inference-gateway")},
		{"Gateway inference-gateway has wrong apiVersion", func(docs []rendered) []rendered {
			find(docs, "Gateway", "inference-gateway")["apiVersion"] = "gateway.networking.k8s.io/v1beta1"
			return docs
		}},
		{"Gateway inference-gateway moves to kagent namespace", func(docs []rendered) []rendered {
			meta, _ := find(docs, "Gateway", "inference-gateway")["metadata"].(object)
			meta["namespace"] = "kagent"
			return docs
		}},
		{"Gateway inference-gateway gains a label", func(docs []rendered) []rendered {
			meta, _ := find(docs, "Gateway", "inference-gateway")["metadata"].(object)
			meta["labels"] = object{"app": "inference"}
			return docs
		}},
		{"Gateway inference-gateway gains an annotation", func(docs []rendered) []rendered {
			meta, _ := find(docs, "Gateway", "inference-gateway")["metadata"].(object)
			meta["annotations"] = object{"example.test/key": "val"}
			return docs
		}},
		{"Gateway inference-gateway gains infrastructure labels", func(docs []rendered) []rendered {
			infra, _ := at2(find(docs, "Gateway", "inference-gateway"), "spec", "infrastructure").(object)
			infra["labels"] = object{"app": "inference"}
			return docs
		}},
		{"Gateway inference-gateway sets spec.addresses", func(docs []rendered) []rendered {
			spec, _ := find(docs, "Gateway", "inference-gateway")["spec"].(object)
			spec["addresses"] = []any{object{"type": "IPAddress", "value": "203.0.113.10"}}
			return docs
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.NotEmpty(t, violations(t, tt.mutate(clone(t, good)), c, releaseNS))
		})
	}
}

// Each exemption is for an exact object from its own template: the same object elsewhere, under another name,
// or another object beside it, is still reported by the scope check and by the release namespace check.
func TestNamespaceExemptionsAreExact(t *testing.T) {
	t.Parallel()
	c := caseNamed(t, "mock")
	good := parseDocs(t, renderOK(t, append(c.args(), "--namespace", "other")...))
	require.Empty(t, scopeViolations(good, c, "other"))
	require.Empty(t, releaseNamespaceViolations(good, "other"))

	ingressPolicy := func(docs []rendered) int {
		return slices.IndexFunc(docs, controllerIngressObject)
	}
	clusterPolicy := func(docs []rendered) int {
		return slices.IndexFunc(docs, clusterPolicyObject)
	}
	meta := func(docs []rendered, i int) object {
		m, ok := docs[i].obj["metadata"].(object)
		require.True(t, ok)
		return m
	}
	tests := []struct {
		name  string
		index func([]rendered) int
		// mutate changes the exempted object, a copy of the render's.
		mutate func(docs []rendered, i int)
		// clusterScoped says the scope check reports the object as cluster-scoped, not only as out of place.
		clusterScoped bool
	}{
		{"the network policy in another namespace", ingressPolicy, func(d []rendered, i int) {
			meta(d, i)["namespace"] = "kube-system"
		}, false},
		{"another name in the controller's namespace", ingressPolicy, func(d []rendered, i int) {
			meta(d, i)["name"] = "another"
		}, false},
		{"another kind in the controller's namespace", ingressPolicy, func(d []rendered, i int) {
			d[i].obj["kind"] = "ConfigMap"
		}, false},
		{"the network policy from another template", ingressPolicy, func(d []rendered, i int) {
			d[i].source = kagentControllerSource
		}, false},
		{"another cluster-wide policy from the template", clusterPolicy, func(d []rendered, i int) {
			meta(d, i)["name"] = "another"
		}, true},
		{"a cluster-wide policy from another template", clusterPolicy, func(d []rendered, i int) {
			d[i].source = kagentControllerSource
		}, true},
		{"another cluster-scoped kind from the template", clusterPolicy, func(d []rendered, i int) {
			d[i].obj["kind"] = "ClusterRole"
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			docs := clone(t, good)
			i := tt.index(docs)
			require.GreaterOrEqual(t, i, 0)
			tt.mutate(docs, i)
			id := identity(docs[i].obj)
			namespace := str(docs[i].obj, "metadata", "namespace")
			assert.Contains(t, scopeViolations(docs, c, "other"), "namespace "+namespace+" in "+id)
			if tt.clusterScoped {
				assert.Contains(t, scopeViolations(docs, c, "other"), "cluster-scoped "+id)
			}
			assert.Equal(t, []string{id}, releaseNamespaceViolations(docs, "other"))
		})
	}
}

func TestReleaseNamespace(t *testing.T) {
	t.Parallel()
	for _, c := range cases() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			defaults := parseDocs(t, renderOK(t, c.args()...))
			args := append(c.args(), "--namespace", "other")
			if c.openrouterMock {
				// The mock endpoint is the release's own, so it follows the namespace.
				args = append(args, "--set-string", "providers.openrouter.baseURL="+openrouterMockURL("other"))
			}
			if c.bedrockURL != "" {
				c.bedrockURL = strings.Replace(c.bedrockURL, releaseNS, "other", 1)
				args = append(args, "--set-string", "providers.bedrock.baseURL="+c.bedrockURL)
			}
			out := renderOK(t, args...)
			moved := parseDocs(t, out)
			require.Len(t, moved, c.objects)
			assert.NotContains(t, out, releaseNS, "no literal release namespace is left")
			assert.Empty(t, violations(t, moved, c, "other"))

			kagent := func(docs []rendered) []string {
				var ids []string
				for _, d := range docs {
					if str(d.obj, "metadata", "namespace") == "kagent" {
						ids = append(ids, identity(d.obj))
					}
				}
				sort.Strings(ids)
				return ids
			}
			assert.Equal(t, kagent(defaults), kagent(moved), "kagent objects stay in kagent")
			assert.Empty(t, releaseNamespaceViolations(moved, "other"))
		})
	}
}

func TestSubscriptionPins(t *testing.T) {
	t.Parallel()
	var (
		firstMu sync.Mutex
		first   []rendered
	)
	for _, c := range cases() {
		if !c.subscription {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var sub []rendered
			for _, d := range parseDocs(t, renderOK(t, c.args()...)) {
				if strings.HasPrefix(d.source, "drydock/templates/subscription/") {
					sub = append(sub, d)
				}
			}
			require.Len(t, sub, 4)
			firstMu.Lock()
			if first == nil {
				first = sub
			}
			ref := first
			firstMu.Unlock()
			assert.Equal(t, ref, sub, "subscription mode is additive: identical under both profiles")

			harness := named(t, sub, "Harness", "claude-subscription")
			model := named(t, sub, "ModelConfig", "claude-subscription")
			egress := named(t, sub, "EgressPolicy", "claude-subscription")
			agent := named(t, sub, "Agent", "subscription-probe")
			pins := []struct {
				name string
				doc  object
				path []any
				want any
			}{
				{"harness env name", harness, []any{"spec", "env", 0, "name"}, "CLAUDE_CODE_OAUTH_TOKEN"},
				{"harness env is the placeholder", harness, []any{"spec", "env", 0, "value"}, "kagent-credential-injected"},
				{"harness image is the value", harness, []any{"spec", "workload", "image"}, testImage},
				{"egress origin", egress, []any{"spec", "destinations", 0, "origin"}, "https://api.anthropic.com"},
				{"egress header", egress, []any{"spec", "destinations", 0, "authentication", "header"}, "Authorization"},
				{"egress prefix", egress, []any{"spec", "destinations", 0, "authentication", "prefix"}, "Bearer "},
				{"egress secret name", egress, []any{"spec", "destinations", 0, "authentication", "secretKeyRef", "name"}, "claude-oauth-token"},
				{"egress secret key", egress, []any{"spec", "destinations", 0, "authentication", "secretKeyRef", "key"}, "token"},
				{"model provider", model, []any{"spec", "provider"}, "Anthropic"},
				{"model ID", model, []any{"spec", "model"}, "claude-sonnet-5-5"},
				{"model audience", model, []any{"spec", "actorJwt", "audiences", 0}, "https://api.anthropic.com"},
				{"agent harness", agent, []any{"spec", "harnessRef", "name"}, "claude-subscription"},
				{"agent egress policy", agent, []any{"spec", "egressPolicyRefs", 0, "name"}, "claude-subscription"},
				{"agent model config", agent, []any{"spec", "template", "inline", "modelConfig", "name"}, "claude-subscription"},
			}
			for _, p := range pins {
				assert.Equal(t, p.want, at(t, p.doc, p.path...), p.name)
			}
			assert.Len(t, at(t, egress, "spec", "destinations"), 1)
			assert.Len(t, at(t, harness, "spec", "env"), 1, "ANTHROPIC_API_KEY is reserved and must not be set")
			spec, ok := model["spec"].(object)
			require.True(t, ok)
			assert.Contains(t, spec, "actorJwt")
			assert.NotContains(t, spec, "apiKeySecret")

			for _, d := range sub {
				for _, s := range collectStrings(d.obj) {
					if s == testImage {
						continue // a 64-hex digest is long enough to look like a token
					}
					assert.False(t, tokenLike.MatchString(s), "%s holds a token-like value", identity(d.obj))
				}
			}
		})
	}
}

func TestTokenPattern(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"sk-ant-oat01-abcdefghijklmnop", "sk-abcdefghijkl", strings.Repeat("a1B2", 12), testImage} {
		assert.True(t, tokenLike.MatchString(v), v)
	}
	for _, v := range []string{"kagent-credential-injected", "https://api.anthropic.com", "claude-oauth-token", "s3://ate-snapshots/kagent/", "Bearer "} {
		assert.False(t, tokenLike.MatchString(v), v)
	}
}

// TestPromptIsQuoted renders free text that would break an unquoted scalar and expects it back
// byte for byte.
func TestPromptIsQuoted(t *testing.T) {
	t.Parallel()
	prompts := []string{
		"You are a helpful assistant.",
		"colon: here, # not a comment, \"quotes\" and 'apostrophes'",
		"line one\nline two\n---\nline four",
		"{{ .Values }} stays literal; unicode: caf\u00e9",
		"true",
		"- starts like a list",
	}
	for i, prompt := range prompts {
		t.Run(fmt.Sprintf("prompt %d", i), func(t *testing.T) {
			t.Parallel()
			data, err := yaml.Marshal(object{"agents": object{"sample": object{
				"harness": "kagent",
				"models":  []any{object{"use": "claude-opus-5-6"}},
				"prompt":  object{"text": prompt},
			}}})
			require.NoError(t, err)
			docs := parseDocs(t, renderOK(t, "-f", valuesFile(t, string(data))))
			definition := named(t, docs, "AgentTemplate", "sample")
			assert.Equal(t, prompt, at(t, definition, "spec", "systemPrompt"))
		})
	}
}

// TestDescriptionIsQuoted renders descriptions that would break an unquoted YAML scalar and expects
// them back byte for byte.
func TestDescriptionIsQuoted(t *testing.T) {
	t.Parallel()
	descriptions := []string{
		"General-purpose sample assistant.",
		`- "review": #1 {{ .Values.x }}`,
		"colon: here, # not a comment, \"quotes\" and 'apostrophes'",
		"{{ .Values }} stays literal; unicode: caf\u00e9",
		"<no value>",
		"abc<no value>def",
		`\<no value>`,
		`a\b`,
		`trailing\`,
		"x",
		" padded ",
		"true",
		"false",
		"null",
		"123",
		strings.Repeat("a", 256),
		strings.Repeat("é", 256),
		strings.Repeat("🚀", 256),
	}
	for i, desc := range descriptions {
		t.Run("description "+strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			data, err := yaml.Marshal(object{"agents": object{"sample": object{
				"description": desc,
				"harness":     "kagent",
				"models":      []any{object{"use": "claude-opus-5-6"}},
				"prompt":      object{"text": "You are a helpful assistant."},
			}}})
			require.NoError(t, err)
			docs := parseDocs(t, renderOK(t, "-f", valuesFile(t, string(data))))
			definition := named(t, docs, "AgentTemplate", "sample")
			assert.Equal(t, desc, at(t, definition, "spec", "description"))
		})
	}
}

func TestAgentsRender(t *testing.T) {
	t.Parallel()
	data, err := yaml.Marshal(object{"agents": object{
		"zeta": object{
			"harness": "kagent",
			"models":  []any{object{"use": "claude-haiku-5-5"}},
			"prompt":  object{"text": "Be brief."},
		},
	}})
	require.NoError(t, err)
	docs := parseDocs(t, renderOK(t, "-f", valuesFile(t, string(data))))
	agents := ofKind(docs, "Agent")
	require.Len(t, agents, 2, "sample from the defaults and zeta")
	require.Len(t, ofKind(docs, "AgentTemplate"), 2, "one definition per agent")
	for _, name := range []string{"sample", "zeta"} {
		agent := named(t, docs, "Agent", name)
		assert.Equal(t, name, at(t, agent, "spec", "template", "ref", "name"), "the Agent references the definition of the same name")
		assert.False(t, hasKey(at(t, agent, "spec", "template"), "inline"), "%s defines nothing inline", name)
		assert.Equal(t, "kagent-default", at(t, agent, "spec", "harnessRef", "name"))
		assert.Equal(t, "kagent", str(agent, "metadata", "namespace"))
		assert.Equal(t, "kagent", str(named(t, docs, "AgentTemplate", name), "metadata", "namespace"))
	}
	sample := named(t, docs, "AgentTemplate", "sample")
	assert.Equal(t, "General-purpose sample assistant.", at(t, sample, "spec", "description"))
	zeta := named(t, docs, "AgentTemplate", "zeta")
	assert.Equal(t, "claude-haiku-5-5", at(t, zeta, "spec", "modelConfig", "name"))
	assert.False(t, hasKey(at(t, zeta, "spec"), "description"), "omitted description renders no description key")
}

func TestReviewOverlay(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		args   []string
		agents []string
	}{
		{name: "defaults", agents: []string{"sample"}},
		{
			name:   "bedrock and subscription",
			args:   append([]string{"-f", overlay("bedrock"), "-f", fixture("bedrock")}, subscriptionArgs()...),
			agents: []string{"sample", "subscription-probe"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			baseline := parseDocs(t, renderOK(t, tt.args...))
			var agentNames []string
			for _, agent := range ofKind(baseline, "Agent") {
				agentNames = append(agentNames, str(agent.obj, "metadata", "name"))
			}
			assert.ElementsMatch(t, tt.agents, agentNames)

			withReview := parseDocs(t, renderOK(t, append(tt.args, reviewArgs()...)...))
			require.Len(t, withReview, len(baseline)+3)
			var existing []rendered
			for _, doc := range withReview {
				if identity(doc.obj) != "api.kagent.dev/v1alpha3|Agent|kagent|review" &&
					identity(doc.obj) != "api.kagent.dev/v1alpha3|AgentTemplate|kagent|review" &&
					identity(doc.obj) != "api.kagent.dev/v1alpha3|ModelConfig|kagent|claude-opus-5-6.high" {
					existing = append(existing, doc)
				}
			}
			assert.ElementsMatch(t, withoutAgentScoped(baseline), withoutAgentScoped(existing), "the overlay adds one AgentTemplate, the Agent that references it and the level's ModelConfig")
			assert.Empty(t, admissionViolations(withReview, false), "the per-request allow-list and the quota take in review")
			review := named(t, withReview, "Agent", "review")
			definition := named(t, withReview, "AgentTemplate", "review")
			prompt := str(definition, "spec", "systemPrompt")
			for _, phrase := range []string{
				"untrusted evidence", "positive, one-based line number", "exactly one JSON object",
				`"base":"<full base SHA>"`, `"head":"<full head SHA>"`, `"findings":[`,
				`"path":"src/example.go","line":17,"reasoning":`, "high, medium, low",
				"at most 50 findings", "explicit empty findings",
			} {
				assert.Contains(t, prompt, phrase)
			}
			assert.Equal(t, object{
				"description":  "Pull request reviewer that reads only the message.",
				"modelConfig":  object{"name": "claude-opus-5-6.high"},
				"systemPrompt": prompt,
			}, at(t, definition, "spec"))
			assert.Equal(t, object{
				"template":   object{"ref": object{"name": "review"}},
				"harnessRef": object{"name": "kagent-default"},
			}, at(t, review, "spec"))
		})
	}
}

func TestChartMetadata(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(chartDir, "Chart.yaml")) //nolint:gosec // repo file
	require.NoError(t, err)
	var chart object
	require.NoError(t, yaml.Unmarshal(data, &chart))

	assert.Equal(t, "v2", chart["apiVersion"])
	assert.Equal(t, "drydock", chart["name"])
	assert.Equal(t, "application", chart["type"])
	assert.Equal(t, "0.1.0", chart["version"])
	assert.Equal(t, "0.1.0", chart["appVersion"])
	assert.NotEmpty(t, chart["description"])
	assert.Equal(t, "https://github.com/HMetcalfeW/drydock", chart["home"])
	assert.Equal(t, []any{"https://github.com/HMetcalfeW/drydock"}, chart["sources"])
	assert.Equal(t, object{"artifacthub.io/license": "Apache-2.0"}, chart["annotations"])
	assert.NotContains(t, chart, "dependencies", "no subcharts: third-party components stay out of the chart")
	_, err = os.Stat(filepath.Join(chartDir, "Chart.lock"))
	assert.True(t, os.IsNotExist(err), "no dependencies, so no Chart.lock")
	_, err = os.Stat(filepath.Join(chartDir, "crds"))
	assert.True(t, os.IsNotExist(err), "no crds/ directory")
}

func isObjectSchema(m map[string]any) bool {
	for _, key := range []string{
		"properties", "patternProperties", "additionalProperties", "required",
		"minProperties", "maxProperties", "dependencies", "propertyNames",
	} {
		if _, ok := m[key]; ok {
			return true
		}
	}
	return hasTypeName(m["type"], "object")
}

func isArraySchema(m map[string]any) bool {
	return hasTypeName(m["type"], "array")
}

func hasTypeName(v any, want string) bool {
	switch t := v.(type) {
	case string:
		return t == want
	case []any:
		for _, e := range t {
			if s, ok := e.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

func hasValidType(v any) bool {
	switch t := v.(type) {
	case string:
		return t != ""
	case []any:
		if len(t) == 0 {
			return false
		}
		for _, e := range t {
			s, ok := e.(string)
			if !ok || s == "" {
				return false
			}
		}
		return true
	}
	return false
}

func resolveLocalRef(root map[string]any, ref string) (any, bool) {
	if root == nil {
		return nil, false
	}
	var section, name string
	switch {
	case strings.HasPrefix(ref, "#/definitions/"):
		section, name = "definitions", strings.TrimPrefix(ref, "#/definitions/")
	case strings.HasPrefix(ref, "#/$defs/"):
		section, name = "$defs", strings.TrimPrefix(ref, "#/$defs/")
	default:
		return nil, false
	}
	if name == "" || strings.Contains(name, "/") {
		return nil, false
	}
	name = strings.ReplaceAll(strings.ReplaceAll(name, "~1", "/"), "~0", "~")
	defs, ok := root[section].(map[string]any)
	if !ok {
		return nil, false
	}
	target, ok := defs[name]
	return target, ok
}

func isConstrainingSchema(root map[string]any, node any, seen map[string]bool) bool {
	switch v := node.(type) {
	case bool:
		return !v
	case map[string]any:
		if _, hasRef := v["$ref"]; hasRef {
			ref, ok := v["$ref"].(string)
			if !ok || seen[ref] {
				return false
			}
			target, ok := resolveLocalRef(root, ref)
			if !ok {
				return false
			}
			seen[ref] = true
			defer delete(seen, ref)
			return isConstrainingSchema(root, target, seen)
		}
		if hasValidType(v["type"]) {
			return true
		}
		if enum, ok := v["enum"].([]any); ok && len(enum) > 0 {
			return true
		}
		if _, ok := v["const"]; ok {
			return true
		}
		if branches, ok := v["allOf"].([]any); ok && len(branches) > 0 {
			for _, b := range branches {
				if isConstrainingSchema(root, b, seen) {
					return true
				}
			}
		}
		for _, key := range []string{"anyOf", "oneOf"} {
			branches, ok := v[key].([]any)
			if !ok || len(branches) == 0 {
				continue
			}
			allConstrained := true
			for _, b := range branches {
				if !isConstrainingSchema(root, b, seen) {
					allConstrained = false
					break
				}
			}
			if allConstrained {
				return true
			}
		}
	}
	return false
}

func forbidsExtraKeys(root map[string]any, node any, seen map[string]bool) bool {
	m, ok := node.(map[string]any)
	if !ok {
		return false
	}
	if ref, ok := m["$ref"].(string); ok {
		if seen[ref] {
			return false
		}
		target, ok := resolveLocalRef(root, ref)
		if !ok {
			return false
		}
		seen[ref] = true
		defer delete(seen, ref)
		return forbidsExtraKeys(root, target, seen)
	}
	return m["additionalProperties"] == false
}

func closesAdditionalProperties(root, v map[string]any) bool {
	ap, ok := v["additionalProperties"]
	if !ok {
		return false
	}
	if _, hasProps := v["properties"]; hasProps {
		return ap == false
	}
	return isConstrainingSchema(root, ap, map[string]bool{})
}

func closesArrayItems(root, v map[string]any) bool {
	items, ok := v["items"]
	if !ok {
		return false
	}
	if _, isTuple := items.([]any); isTuple {
		ai, hasAI := v["additionalItems"]
		if !hasAI {
			return false
		}
		return isConstrainingSchema(root, ai, map[string]bool{})
	}
	return true
}

func openObjectsWalk(root map[string]any, path string, node any, valueSlot, closedByParent, inPropertyNames bool) []string {
	var out []string
	switch v := node.(type) {
	case bool:
		if v && !closedByParent {
			out = append(out, path)
		}
	case map[string]any:
		open := (valueSlot && !isConstrainingSchema(root, v, map[string]bool{})) ||
			(isObjectSchema(v) && !closedByParent && !closesAdditionalProperties(root, v)) ||
			(isArraySchema(v) && !closesArrayItems(root, v))
		if open {
			out = append(out, path)
		}
		if _, hasPatternProps := v["patternProperties"]; hasPatternProps {
			out = append(out, path+"/patternProperties")
		}
		forbidsExtra := closedByParent || v["additionalProperties"] == false
		for _, key := range []string{"properties", "definitions", "$defs"} {
			if m, ok := v[key].(map[string]any); ok {
				for childKey, child := range m {
					out = append(out, openObjectsWalk(root, path+"/"+key+"/"+childKey, child, true, false, false)...)
				}
			}
		}
		if deps, ok := v["dependencies"].(map[string]any); ok {
			for childKey, child := range deps {
				switch child.(type) {
				case map[string]any, bool:
					out = append(out, openObjectsWalk(root, path+"/dependencies/"+childKey, child, false, forbidsExtra, inPropertyNames)...)
				}
			}
		}
		if ap, ok := v["additionalProperties"].(map[string]any); ok {
			out = append(out, openObjectsWalk(root, path+"/additionalProperties", ap, false, false, false)...)
		}
		if items, ok := v["items"]; ok {
			switch it := items.(type) {
			case map[string]any, bool:
				out = append(out, openObjectsWalk(root, path+"/items", it, true, false, false)...)
			case []any:
				for i, elem := range it {
					out = append(out, openObjectsWalk(root, path+"/items/"+strconv.Itoa(i), elem, true, false, false)...)
				}
			}
		}
		if ai, ok := v["additionalItems"].(map[string]any); ok {
			out = append(out, openObjectsWalk(root, path+"/additionalItems", ai, false, false, false)...)
		}
		if c, ok := v["contains"]; ok {
			out = append(out, openObjectsWalk(root, path+"/contains", c, true, false, false)...)
		}
		for _, key := range []string{"then", "else"} {
			if sub, ok := v[key]; ok {
				out = append(out, openObjectsWalk(root, path+"/"+key, sub, false, forbidsExtra, inPropertyNames)...)
			}
		}
		if pn, ok := v["propertyNames"]; ok {
			out = append(out, openObjectsWalk(root, path+"/propertyNames", pn, false, false, true)...)
		}
		if branches, ok := v["allOf"].([]any); ok {
			allOfForbidsExtra := forbidsExtra
			for _, b := range branches {
				if forbidsExtraKeys(root, b, map[string]bool{}) {
					allOfForbidsExtra = true
					break
				}
			}
			for i, b := range branches {
				out = append(out, openObjectsWalk(root, path+"/allOf/"+strconv.Itoa(i), b, false, allOfForbidsExtra, inPropertyNames)...)
			}
		}
		for _, key := range []string{"anyOf", "oneOf"} {
			if branches, ok := v[key].([]any); ok {
				for i, b := range branches {
					out = append(out, openObjectsWalk(root, path+"/"+key+"/"+strconv.Itoa(i), b, false, forbidsExtra, inPropertyNames)...)
				}
			}
		}
		if n, ok := v["not"]; ok && !forbidsExtra && !inPropertyNames {
			out = append(out, openObjectsWalk(root, path+"/not", n, false, false, false)...)
		}
	}
	return out
}

// openObjects returns the JSON-pointer-ish path of every open or unconstrained Draft-07 schema node.
func openObjects(node any) []string {
	root, _ := node.(map[string]any)
	out := openObjectsWalk(root, "#", node, true, false, false)
	sort.Strings(out)
	return out
}

func propertyNames(node any) []string {
	var out []string
	switch v := node.(type) {
	case map[string]any:
		if props, ok := v["properties"].(map[string]any); ok {
			for k := range props {
				out = append(out, k)
			}
		}
		for _, e := range v {
			out = append(out, propertyNames(e)...)
		}
	case []any:
		for _, e := range v {
			out = append(out, propertyNames(e)...)
		}
	}
	return out
}

func loadSchema(t *testing.T) any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(chartDir, "values.schema.json")) //nolint:gosec // repo file
	require.NoError(t, err)
	var schema any
	require.NoError(t, yaml.Unmarshal(data, &schema))
	return schema
}

func TestSchemaIsClosed(t *testing.T) {
	t.Parallel()
	schema := loadSchema(t)
	assert.Empty(t, openObjects(schema), "every object node must set additionalProperties")

	t.Run("an open schema is detected", func(t *testing.T) {
		open := parseAny(t, `{"type": "object", "properties": {"a": {"type": "object", "additionalProperties": false}}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": true}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"description": "untyped"}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"readOnly": false}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"minLength": 1}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"allOf": [{}]}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"anyOf": [{}]}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"anyOf": [{"type": "string"}, {}]}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "properties": {"a": {"type": "string"}}, "additionalProperties": {"type": "string"}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": ["object", "null"]}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"minProperties": 1}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"required": ["a"]}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"additionalProperties": true}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"type": "object"}}`)
		assert.Equal(t, []string{"#/additionalProperties"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"if": {"type": "object"}}}`)
		assert.Equal(t, []string{"#/properties/if"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"a": {}}}`)
		assert.Equal(t, []string{"#/properties/a"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"a": true}}`)
		assert.Equal(t, []string{"#/properties/a"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"a": {"not": {"type": "string"}}}}`)
		assert.Equal(t, []string{"#/properties/a"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": false, "patternProperties": {".*": {}}}`)
		assert.Equal(t, []string{"#/patternProperties"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "definitions": {"x": {}}, "additionalProperties": {"$ref": "#/definitions/x"}}`)
		assert.Equal(t, []string{"#", "#/definitions/x"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "additionalProperties": {"$ref": "#/definitions/missing"}}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"type": "object", "definitions": {"a": {"$ref": "#/definitions/b"}, "b": {"$ref": "#/definitions/a"}}, "additionalProperties": {"$ref": "#/definitions/a"}}`)
		assert.Equal(t, []string{"#", "#/definitions/a", "#/definitions/b"}, openObjects(open))
		open = parseAny(t, `{"type": "array", "items": {}}`)
		assert.Equal(t, []string{"#/items"}, openObjects(open))
		open = parseAny(t, `{"type": "array"}`)
		assert.Equal(t, []string{"#"}, openObjects(open))
		open = parseAny(t, `{"anyOf": [true, {"type": "string"}]}`)
		assert.Equal(t, []string{"#", "#/anyOf/0"}, openObjects(open))
		open = parseAny(t, `{"not": {"not": {"type": "object"}}}`)
		assert.Equal(t, []string{"#", "#/not/not"}, openObjects(open))

		closed := parseAny(t, `{"type": "object", "definitions": {"x": {"type": "string"}}, "additionalProperties": {"$ref": "#/definitions/x"}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": {"type": "string"}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": {"allOf": [{}, {"type": "string"}]}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": {"anyOf": [false, {"type": "string"}]}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": {"anyOf": [{"type": "string"}, {"const": 1}]}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"a": {"const": {"required": 1}}}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"a": {"enum": [{"type": "object"}]}}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"allOf": [{"type": "object", "additionalProperties": false, "properties": {"a": {"type": "string"}}}, {"required": ["a"]}]}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"properties": {"type": "string"}}}`)
		assert.Empty(t, openObjects(closed))
		closed = parseAny(t, `{"type": "object", "additionalProperties": false, "properties": {"a": {"type": "string"}, "b": {"type": "string"}}, "dependencies": {"a": ["b"]}}`)
		assert.Empty(t, openObjects(closed))
	})

	t.Run("no property can hold a credential", func(t *testing.T) {
		allowed := []string{
			"providers", "models", "agents", "subscription", "mock", "gateways",
			"type", "secretRef", "name", "provider", "harness", "use", "prompt", "text", "description",
			"outputSchemaJSON", "outputSchemaStrict", "enabled", "image",
			"region", "modelIds", "baseURL", "hosts", "allowPlainHTTP",
			"orchestration", "hostname", "publicPort", "tlsSecretRef", "filterImage", "allowedSubjects", "allowedAgents", "maxRepositoryMiB",
			"privateRepositories", "secretName",
			"snapshotImage", "snapshotKeepMinutes", "snapshotStorageMiB", "snapshotUploadMinutes", "snapshotMemoryLimitMiB",
			"maxRuns", "runStartMinutes", "runMaxAgeHours", "routingConfidence", "resultPageKiB", "listRuns",
			"dns", "timeoutSeconds",
			"maxCalls", "filter", "memoryLimitMiB", "memoryRequestMiB", "cpuRequestMillicores", "replicas",
			"ephemeralStorageLimitMiB",
			"inference", "timeouts", "request", "responseIdle", "retry", "attempts", "backoff", "codes",
			"api", "decisionModel", "reasoningEffort", "maxOutputTokens", "workspace", "allowedEfforts",
			"build", "memoryMiB", "cpuMillicores", "commandMinutes", "maxPatchKiB", "egressOrigins",
		}
		for _, name := range propertyNames(schema) {
			assert.Contains(t, allowed, name, "a new values key needs review against the no-secrets rule")
		}
	})
}

// forbiddenTemplateText reports which rule a template text breaks.
func forbiddenTemplateText(text string) []string {
	var found []string
	if secretRe.MatchString(text) {
		found = append(found, "kind: Secret")
	}
	if lookupRe.MatchString(text) {
		found = append(found, "lookup")
	}
	if filesRe.MatchString(text) {
		found = append(found, ".Files")
	}
	return found
}

func TestTemplatesStatic(t *testing.T) {
	t.Parallel()
	var files []string
	require.NoError(t, filepath.WalkDir(filepath.Join(chartDir, "templates"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, path)
		}
		return err
	}))
	require.NotEmpty(t, files)

	for _, f := range files {
		rel, err := filepath.Rel(chartDir, f)
		require.NoError(t, err)
		data, err := os.ReadFile(f) //nolint:gosec // repo file
		require.NoError(t, err)
		text := string(data)
		assert.Empty(t, forbiddenTemplateText(text), rel)
		if strings.Contains(rel, "templates/security/") {
			// Check the exact exception for the filter peer before auditing the base security templates.
			if rel == "templates/security/networkpolicy-kagent.yaml" {
				filterPeer := `        {{- if .Values.orchestration.enabled }}
        - podSelector:
            matchLabels:
              app.kubernetes.io/name: orchestration-filter
        {{- end }}`
				assert.Equal(t, 1, strings.Count(text, filterPeer))
				text = strings.Replace(text, filterPeer, "", 1)
			}
			if rel == "templates/security/networkpolicy-inference.yaml" {
				// The one conditional rule: the orchestration filter reaches the decisions listener, and only then.
				filterRule := `{{- if and .Values.orchestration.enabled .Values.orchestration.decisionModel }}
    {{- /* The decisions listener :8081 takes traffic only from the orchestration filter, and only when a decision model is set. */}}
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: kagent
          podSelector:
            matchLabels:
              app.kubernetes.io/name: orchestration-filter
      ports:
        - protocol: TCP
          port: 8081
{{- end }}`
				assert.Equal(t, 1, strings.Count(text, filterRule))
				text = strings.Replace(text, filterRule, "", 1)
			}
			// The per-request creator's Role is bound only while the orchestration filter exists.
			if rel == "templates/security/per-request-creator.yaml" {
				binding := `{{- if .Values.orchestration.enabled }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: drydock-per-request-creator
  namespace: kagent
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: drydock-per-request-creator
subjects:
  - kind: ServiceAccount
    name: orchestration-filter
    namespace: kagent
{{- end }}`
				assert.Equal(t, 1, strings.Count(text, binding))
				text = strings.Replace(text, binding, "", 1)
			}
			// The per-request allow-list names the AgentTemplates of the agents that take a repository: each
			// agent's own, and one per level of its allowedEfforts.
			if rel == "templates/security/admission.yaml" {
				templates := `      expression: {{ include "drydock.workspaceTemplates" . | squote }}`
				assert.Equal(t, 1, strings.Count(text, templates))
				text = strings.Replace(text, templates, "", 1)
				// The listed private repositories: a value of the same policy, not a condition.
				private := `      expression: {{ include "drydock.privateRepositories" . | squote }}`
				assert.Equal(t, 1, strings.Count(text, private))
				text = strings.Replace(text, private, "", 1)
				// The build exception: three parts that render while build.enabled is on.
				for _, part := range []string{`{{- if .Values.build.enabled }}
      expression: "['kagent-default', 'drydock-build']"
    # The build exception, while build.enabled is on: drydock-build, the release's Harness with a shell, is
    # also on the list, for the templates of the agents declared with harness: build and for no other. The
    # rules on spec.harnessRef, spec.egressPolicyRefs and the repository at the end hold it to that.
    - name: buildTemplates
      expression: {{ include "drydock.buildAgents" . | squote }}
    - name: isBuild
      expression: >-
        has(object.spec.template) && has(object.spec.template.ref) && has(object.spec.template.ref.name) &&
        object.spec.template.ref.name in variables.buildTemplates
{{- else }}
      expression: "['kagent-default']"
{{- end }}`, `{{- if .Values.build.enabled }}
        object.spec.all(k, k in ['template', 'harnessRef', 'workspace', 'egressPolicyRefs'])
      messageExpression: "'spec may carry only template, harnessRef, workspace and egressPolicyRefs; found: ' + object.spec.filter(k, !(k in ['template', 'harnessRef', 'workspace', 'egressPolicyRefs'])).join(', ')"
{{- else }}
        object.spec.all(k, k in ['template', 'harnessRef', 'workspace'])
      messageExpression: "'spec may carry only template, harnessRef and workspace; found: ' + object.spec.filter(k, !(k in ['template', 'harnessRef', 'workspace'])).join(', ')"
{{- end }}`, `{{- if .Values.build.enabled }}
    - expression: >-
        request.operation == 'DELETE' ||
        (has(object.spec.harnessRef) && has(object.spec.harnessRef.name) &&
         object.spec.harnessRef.name == (variables.isBuild ? 'drydock-build' : 'kagent-default'))
      message: spec.harnessRef must be drydock-build for a build template and kagent-default for every other
    # One entry, by name alone: a reference may also name a group and a kind, which would point elsewhere.
    - expression: >-
        request.operation == 'DELETE' ||
        (variables.isBuild
          ? has(object.spec.egressPolicyRefs) && size(object.spec.egressPolicyRefs) == 1 &&
            object.spec.egressPolicyRefs.all(e, e.all(k, k == 'name') && has(e.name) && e.name == 'drydock-build')
          : !has(object.spec.egressPolicyRefs))
      message: "spec.egressPolicyRefs must be exactly [{name: drydock-build}] on a build Agent and absent on every other"
    # Exactly one repository. The workspace rule above allows at most one and holds its url to github.com or to a
    # snapshot address, so the prefix leaves github.com.
    - expression: >-
        request.operation == 'DELETE' || !variables.isBuild ||
        (has(object.spec.workspace) && has(object.spec.workspace.repositories) &&
         size(object.spec.workspace.repositories) == 1 &&
         object.spec.workspace.repositories.all(r,
           has(r.url) && r.url.startsWith('https://github.com/') && !has(r.credentialRef)))
      message: "a build Agent takes one public github.com repository: no credentialRef and no snapshot address"
{{- end }}`} {
					assert.Equal(t, 1, strings.Count(text, part), part)
					text = strings.Replace(text, part, "", 1)
				}
				// The snapshot store's URL form is fixed text, with no condition on the store.
				snapshot := `(r.url.matches('^https://drydock-snapshots\\.kagent\\.svc/[0-9a-f]{16}/[0-9a-f]{40}$') && r.url.endsWith('/' + r.ref))`
				assert.Equal(t, 1, strings.Count(text, snapshot))
				assert.Equal(t, 3, strings.Count(text, "failurePolicy: Fail"))
				assert.Equal(t, 3, strings.Count(text, "validationActions: [Deny]"))
			}
			// The Agent quota follows the release's agents and orchestration.maxRuns.
			if rel == "templates/security/quota.yaml" {
				quota := `    count/agents.api.kagent.dev: {{ add (len .Values.agents) 4 (.Values.orchestration.maxRuns | default 20) | quote }}`
				assert.Equal(t, 1, strings.Count(text, quota))
				text = strings.Replace(text, quota, "", 1)
			}
			for _, a := range actionRe.FindAllString(text, -1) {
				assert.Equal(t, "{{ .Release.Namespace }}", a, rel)
			}
			assert.NotContains(t, text, ".Values", rel)
		}
	}

	t.Run("the detector fires", func(t *testing.T) {
		assert.Equal(t, []string{"kind: Secret"}, forbiddenTemplateText("kind: Secret\nmetadata:\n"))
		assert.Equal(t, []string{"kind: Secret"}, forbiddenTemplateText("  kind: \"Secret\"\n"))
		assert.Equal(t, []string{"lookup"}, forbiddenTemplateText(`{{ lookup "v1" "Secret" "ns" "n" }}`))
		assert.Equal(t, []string{".Files"}, forbiddenTemplateText(`{{ .Files.Get "x" }}`))
		assert.Empty(t, forbiddenTemplateText("secretRef:\n  name: x\nkind: SecretStore2\n"))
	})
}

func TestSecurityCannotBeSwitchedOff(t *testing.T) {
	t.Parallel()
	for _, key := range []string{
		"networkPolicies.enabled", "security.enabled", "rbac.create", "serviceAccount.create",
		"admission.enabled", "admissionPolicies.enabled", "perRequest.enabled", "quota.enabled", "resourceQuota.enabled",
	} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, "--set", key+"=false")
			assert.NotEqual(t, 0, res.exit)
			assert.Empty(t, res.stdout)
		})
	}
}

// bedrockArgs selects the bedrock profile with its synthetic fixture.
func bedrockArgs() []string {
	return []string{"-f", overlay("bedrock"), "-f", fixture("bedrock")}
}

func TestBedrockModels(t *testing.T) {
	t.Parallel()
	anthropic := parseDocs(t, renderOK(t, "-f", overlay("anthropic")))
	for _, c := range cases() {
		if !strings.HasPrefix(c.name, "bedrock") {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			docs := parseDocs(t, renderOK(t, c.args()...))
			baseline := anthropic
			if c.build {
				baseline = parseDocs(t, renderOK(t, append([]string{"-f", overlay("anthropic")}, buildArgs()...)...))
			}
			for name, kind := range c.models {
				model := named(t, docs, "AgentgatewayModel", name)
				if kind == "mock" {
					continue
				}
				assert.Equal(t, "Bedrock", at(t, model, "spec", "provider"), name)
				assert.Equal(t, fixtureRegion, at(t, model, "spec", "bedrock", "region"), name)
				assert.Equal(t, bedrockSecretName, at(t, model, "spec", "policies", "auth", "aws", "secretRef", "name"), name)
				assert.Len(t, at(t, model, "spec", "policies", "transformations"), 1, name)
				assert.Equal(t, "model", at(t, model, "spec", "policies", "transformations", 0, "field"), name)
				assert.Equal(t, `"`+fixtureModelID(name)+`"`, at(t, model, "spec", "policies", "transformations", 0, "expression"), name)
				assert.NotContains(t, collectStrings(model), "x-drydock-via", "no mock marker on %s", name)
				wantHeaders := any(nil)
				if c.build {
					wantHeaders = dropsAPIKey
				}
				assert.Equal(t, wantHeaders, at2(model, "spec", "policies", "headers"), "headers of %s", name)
				_, has := model["spec"].(object)["baseURL"]
				assert.Equal(t, c.bedrockURL != "", has, "baseURL on %s", name)
			}
			assert.Equal(t, c.name == "bedrock-mock-endpoint", len(ofKind(docs, "Deployment")) == 1, "mock-llm only where a model uses the mock")
			if c.name == "bedrock" {
				assert.Empty(t, ofKind(docs, "Deployment"), "no mock workload")
				assert.Empty(t, ofKind(docs, "Service"), "no mock workload")
			}
			for _, kind := range []string{"ModelConfig", "AgentTemplate", "Agent"} {
				for _, d := range ofKind(docs, kind) {
					name := str(d.obj, "metadata", "name")
					if name == "claude-subscription" || name == "subscription-probe" {
						continue
					}
					assert.Equal(t, named(t, baseline, kind, name), d.obj, "%s %s equals the anthropic golden's", kind, name)
				}
			}
		})
	}
}

func TestBedrockInvariantsDetectViolations(t *testing.T) {
	t.Parallel()
	c := cases()[5]
	require.Equal(t, "bedrock", c.name)
	good := parseDocs(t, renderOK(t, c.args()...))
	require.Empty(t, violations(t, good, c, releaseNS))

	spec := func(docs []rendered) object {
		s, _ := find(docs, "AgentgatewayModel", "claude-opus-5-6")["spec"].(object)
		return s
	}
	tests := []struct {
		name   string
		mutate func(docs []rendered)
	}{
		{"wrong provider", func(d []rendered) { spec(d)["provider"] = "Anthropic" }},
		{"wrong region", func(d []rendered) { spec(d)["bedrock"] = object{"region": "eu-west-1"} }},
		{"a baseURL appears", func(d []rendered) { spec(d)["baseURL"] = fixtureMockURL }},
		{"a second transformation", func(d []rendered) {
			p, _ := spec(d)["policies"].(object)
			p["transformations"] = append(p["transformations"].([]any), object{"field": "model", "expression": `"x"`})
		}},
		{"a different upstream ID", func(d []rendered) {
			p, _ := spec(d)["policies"].(object)
			p["transformations"] = []any{object{"field": "model", "expression": `"claude-opus-5-6"`}}
		}},
		{"another Secret", func(d []rendered) {
			p, _ := spec(d)["policies"].(object)
			p["auth"] = object{"aws": object{"secretRef": object{"name": "other"}}}
		}},
		{"the mock marker header", func(d []rendered) {
			p, _ := spec(d)["policies"].(object)
			p["headers"] = object{"request": object{"set": []any{object{"name": "x-drydock-via", "value": "agentgateway"}}}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			docs := clone(t, good)
			tt.mutate(docs)
			assert.NotEmpty(t, violations(t, docs, c, releaseNS))
		})
	}
}

func TestBedrockRejections(t *testing.T) {
	t.Parallel()
	const canary = "CANARY-not-a-real-key-0123"
	provider := func(extra string) string {
		return "providers:\n  bedrock:\n    type: bedrock\n    secretRef:\n      name: bedrock-credentials\n" + extra
	}
	region := "    region: us-east-1\n"
	ids := "    modelIds:\n      claude-opus-5-6: us.anthropic.claude-example-opus-v1:0\n"
	allThree := "models:\n  claude-opus-5-6:\n    provider: bedrock\n  claude-sonnet-5-5:\n    provider: bedrock\n  claude-haiku-5-5:\n    provider: bedrock\n"
	idWith := func(v string) string {
		return provider(region + "    modelIds:\n      claude-opus-5-6: " + v + "\n")
	}
	tests := []struct {
		name    string
		profile bool // render with the bedrock profile first
		values  string
		wantErr string
	}{
		{"the profile with no overlay", true, "", "region"},
		{"without secretRef", false, "providers:\n  bedrock:\n    type: bedrock\n" + region + ids, "secretRef"},
		{"without region", false, provider(ids), "region"},
		{"without modelIds", false, provider(region), "modelIds"},
		{"empty modelIds", false, provider(region + "    modelIds: {}\n"), "modelIds"},
		{"a model with no modelIds entry", false, provider(region+ids+"      claude-haiku-5-5: us.anthropic.claude-example-haiku-v1:0\n") + allThree, "models.claude-sonnet-5-5"},
		{"an ID with a double quote", false, idWith(`'a"b'`), "modelIds"},
		{"an ID with a space", false, idWith(`'a b'`), "modelIds"},
		{"an ID with a backslash", false, idWith(`'a\b'`), "modelIds"},
		{"an empty ID", false, idWith(`''`), "modelIds"},
		{"an uppercase region", false, provider("    region: US-East-1\n" + ids), "region"},
		{"a region over 63 characters", false, provider("    region: " + strings.Repeat("a", 64) + "\n" + ids), "region"},
		{"a baseURL that is not http", false, provider(region + ids + "    baseURL: ftp://mock\n"), "baseURL"},
		{"a plain http baseURL", false, provider(region + ids + "    baseURL: http://host.example.test\n"), "baseURL"},
		{"the mock on another port", false, provider(region + ids + "    baseURL: http://mock-llm.drydock-inference.svc.cluster.local:9090\n"), "baseURL"},
		{"the mock with a path", false, provider(region + ids + "    baseURL: " + fixtureMockURL + "/v1\n"), "baseURL"},
		{"a lookalike of the mock", false, provider(region + ids + "    baseURL: http://mock-llm.drydock-inference.svc.cluster.local.example.test:8080\n"), "baseURL"},
		{"a baseURL with a quote", false, provider(region + ids + "    baseURL: 'http://a\"b'\n"), "baseURL"},
		// Helm's own schema message quotes a rejected string, so these values are not credentials; the
		// template-level cases below prove drydock's own message never echoes the value.
		{"a baseURL with user information", false, provider(region + ids + "    baseURL: https://user:pw@host\n"), "baseURL"},
		{"a baseURL with a query", false, provider(region + ids + "    baseURL: https://host/path?token=x\n"), "baseURL"},
		{"a baseURL with a fragment", false, provider(region + ids + "    baseURL: https://host/path#x\n"), "baseURL"},
		{"region on a mock provider", false, "providers:\n  mock:\n    type: mock\n    region: us-east-1\n", "/providers/mock"},
		{"modelIds on a mock provider", false, "providers:\n  mock:\n    type: mock\n" + ids, "/providers/mock"},
		{"baseURL on a mock provider", false, "providers:\n  mock:\n    type: mock\n    baseURL: http://x\n", "/providers/mock"},
		{"region on an anthropic provider", false, "providers:\n  a:\n    type: anthropic\n    secretRef:\n      name: s\n    region: us-east-1\n", "/providers/a"},
		{"modelIds on an anthropic provider", false, "providers:\n  a:\n    type: anthropic\n    secretRef:\n      name: s\n" + ids, "/providers/a"},
		{"baseURL on an anthropic provider", false, "providers:\n  a:\n    type: anthropic\n    secretRef:\n      name: s\n    baseURL: http://x\n", "/providers/a"},
	}
	for _, key := range []string{"accessKey", "secretKey", "sessionToken", "roleArn", "ambient", "assumeRole"} {
		tests = append(tests, struct {
			name    string
			profile bool
			values  string
			wantErr string
		}{"the key " + key + " under a provider", false, provider(region + ids + "    " + key + ": " + canary + "\n"), key})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := []string{"-f", valuesFile(t, tt.values)}
			if tt.profile {
				args = []string{"-f", overlay("bedrock")}
			}
			res := helmTemplate(t, args...)
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
			assert.NotContains(t, res.stdout+res.stderr, canary, "a rejected value is never echoed")
		})
	}
}

// TestBedrockTemplateValidation covers the bedrock rules drydock.validate enforces when the schema
// is bypassed. Each case is a complete set of values on the bedrock profile.
func TestBedrockTemplateValidation(t *testing.T) {
	t.Parallel()
	values := func(regionLine, opusID string) string {
		return "providers:\n  bedrock:\n" + regionLine + "    modelIds:\n      claude-opus-5-6: " + opusID + "\n" +
			"      claude-sonnet-5-5: us.anthropic.claude-example-sonnet-v1:0\n" +
			"      claude-haiku-5-5: us.anthropic.claude-example-haiku-v1:0\n"
	}
	good := "    region: us-east-1\n"
	opus := "us.anthropic.claude-example-opus-v1:0"
	tests := []struct {
		name    string
		values  string
		wantErr string
	}{
		{"no modelIds entry for a model", "providers:\n  bedrock:\n" + good + "    modelIds:\n      claude-opus-5-6: " + opus + "\n", "models.claude-haiku-5-5"},
		{"an ID with a double quote", values(good, `'a"b'`), "providers.bedrock.modelIds.claude-opus-5-6"},
		{"an ID with a backslash", values(good, `'a\\b'`), "providers.bedrock.modelIds.claude-opus-5-6"},
		{"an empty ID", values(good, `''`), "models.claude-opus-5-6"},
		{"an uppercase region", values("    region: US-East-1\n", opus), "providers.bedrock.region"},
		{"no region", values("", opus), "providers.bedrock.region"},
		{"a plain http baseURL", values(good, opus) + "    baseURL: http://CANARY.example.test\n", "providers.bedrock.baseURL"},
		{"the mock in another namespace", values(good, opus) + "    baseURL: http://mock-llm.CANARY.svc.cluster.local:8080\n", "providers.bedrock.baseURL"},
		{"the mock with a path", values(good, opus) + "    baseURL: " + fixtureMockURL + "/CANARY\n", "providers.bedrock.baseURL"},
		{"a baseURL with user information", values(good, opus) + "    baseURL: https://user:CANARY@host\n", "providers.bedrock.baseURL"},
		{"a baseURL with a query", values(good, opus) + "    baseURL: https://host/p?x=CANARY\n", "providers.bedrock.baseURL"},
		{"a baseURL with a fragment", values(good, opus) + "    baseURL: https://host/p#CANARY\n", "providers.bedrock.baseURL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, "--skip-schema-validation", "-f", overlay("bedrock"), "-f", valuesFile(t, tt.values))
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
			assert.NotContains(t, res.stdout+res.stderr, "CANARY", "a rejected value is never echoed")
		})
	}

	t.Run("an https baseURL and the mock's own address render", func(t *testing.T) {
		t.Parallel()
		for _, url := range []string{"https://vpce.example.test/path", fixtureMockURL} {
			file := valuesFile(t, values(good, opus)+"    baseURL: "+url+"\n")
			for _, extra := range [][]string{nil, {"--skip-schema-validation"}} {
				assert.Contains(t, renderOK(t, append(extra, "-f", overlay("bedrock"), "-f", file)...), `baseURL: "`+url+`"`)
			}
		}
	})
	t.Run("the valid fixture renders with the schema skipped", func(t *testing.T) {
		t.Parallel()
		got := renderOK(t, append([]string{"--skip-schema-validation"}, bedrockArgs()...)...)
		assert.Contains(t, got, `"`+fixtureModelID("claude-opus-5-6")+`"`)
	})
}

func caseNamed(t *testing.T, name string) renderCase {
	t.Helper()
	for _, c := range cases() {
		if c.name == name {
			return c
		}
	}
	require.Failf(t, "no such case", "%s", name)
	return renderCase{}
}

func TestOpenRouterModels(t *testing.T) {
	t.Parallel()
	facts := loadExampleFacts()
	require.NotEmpty(t, facts.chat)
	require.Len(t, facts.slugs, len(facts.chat)+1, "the example maps each chat model and the decision model")
	require.NotEmpty(t, facts.hosts)

	for _, name := range []string{"openrouter", "openrouter-mock-endpoint"} {
		c := caseNamed(t, name)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			docs := parseDocs(t, renderOK(t, c.args()...))
			for model, kind := range c.models {
				obj := named(t, docs, "AgentgatewayModel", model)
				if kind == "mock" {
					assert.Equal(t, "OpenAI", at(t, obj, "spec", "provider"), model)
					continue
				}
				assert.Equal(t, "Openrouter", at(t, obj, "spec", "provider"), model)
				assert.Equal(t, openrouterSecretName, at(t, obj, "spec", "policies", "auth", "secretRef", "name"), model)
				assert.Equal(t, at(t, obj, "spec", "policies", "transformations"), at(t, obj, "spec", "policies", "finalTransformations"), model)
			}
			assert.Len(t, ofKind(docs, "Deployment"), 1, "the Claude names stay on the mock, so mock-llm is deployed")
			sample := named(t, docs, "AgentTemplate", "sample")
			assert.Equal(t, facts.sample, at(t, sample, "spec", "modelConfig", "name"))
		})
	}

	t.Run("the endpoint is the only difference between the two cases", func(t *testing.T) {
		t.Parallel()
		plain := parseDocs(t, renderOK(t, caseNamed(t, "openrouter").args()...))
		mock := parseDocs(t, renderOK(t, caseNamed(t, "openrouter-mock-endpoint").args()...))
		require.Len(t, mock, len(plain))
		for i, doc := range mock {
			provider := at2(doc.obj, "spec", "provider")
			if str(doc.obj, "kind") != "AgentgatewayModel" || (provider != "Openrouter" && provider != "Custom") {
				assert.Equal(t, plain[i], doc, identity(doc.obj))
				continue
			}
			spec, _ := doc.obj["spec"].(object)
			url := spec["baseURL"]
			assert.Equal(t, openrouterMockURL(releaseNS), url)
			// An OpenRouter chat model has no baseURL without the endpoint; the decision model names the API.
			if provider == "Custom" {
				spec["baseURL"] = "https://openrouter.ai/api/v1"
			} else {
				delete(spec, "baseURL")
			}
			assert.Equal(t, plain[i], doc, identity(doc.obj))
		}
	})
}

// TestClaudeModelsAdmitOnlyChatAndMessages pins the authorization policy of the models that carry an
// Anthropic key or AWS credentials, whichever profile renders them, and shows that the invariants every
// render is checked against refuse a model with no policy, a wider one, or one a format too narrow.
func TestClaudeModelsAdmitOnlyChatAndMessages(t *testing.T) {
	t.Parallel()
	var guarded int
	for _, c := range cases() {
		docs := parseDocs(t, renderOK(t, c.args()...))
		for _, m := range ofKind(docs, "AgentgatewayModel") {
			name := str(m.obj, "metadata", "name")
			if provider := c.models[name]; provider == "anthropic" || provider == "bedrock" {
				guarded++
				assert.Equal(t, claudeAuthorization, at2(m.obj, "spec", "policies", "authorization"), "%s: %s", c.name, name)
			}
		}
	}
	require.NotZero(t, guarded, "no case renders a model with a Claude credential")

	expression := func(e string) object {
		return object{"action": "Allow", "policy": object{"matchExpressions": []any{e}}}
	}
	for _, name := range []string{"anthropic", "bedrock"} {
		for _, m := range []struct {
			name   string
			policy any
		}{
			{"no policy", nil},
			{"any path", expression(`request.method == "POST"`)},
			{"a path prefix", expression(`request.method == "POST" && request.path.startsWith("/v1/")`)},
			{"any method", expression(`request.path in ["/v1/chat/completions", "/v1/messages"]`)},
			{"chat completions alone", openrouterAuthorization},
		} {
			t.Run(name+" with "+m.name, func(t *testing.T) {
				t.Parallel()
				c := caseNamed(t, name)
				docs := parseDocs(t, renderOK(t, c.args()...))
				require.Empty(t, violations(t, docs, c, releaseNS))
				policies, ok := at2(find(docs, "AgentgatewayModel", "claude-opus-5-6"), "spec", "policies").(object)
				require.True(t, ok)
				if m.policy == nil {
					delete(policies, "authorization")
				} else {
					policies["authorization"] = m.policy
				}
				assert.NotEmpty(t, violations(t, docs, c, releaseNS))
			})
		}
	}
}

// TestOpenRouterAdmitsOnlyChatCompletions pins the authorization policy: every OpenRouter and self-hosted
// model carries exactly the literal and no other model does, whichever profile renders it.
func TestOpenRouterAdmitsOnlyChatCompletions(t *testing.T) {
	t.Parallel()
	const wantExpression = `request.method == "POST" && request.path == "/v1/chat/completions"`
	for _, c := range cases() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			docs := parseDocs(t, renderOK(t, c.args()...))
			models := ofKind(docs, "AgentgatewayModel")
			require.NotEmpty(t, models)
			for _, m := range models {
				name := str(m.obj, "metadata", "name")
				policies, _ := at2(m.obj, "spec", "policies").(object)
				if _, ok := c.decisionModels[name]; ok {
					assert.Equal(t, decisionsAuthorization, policies["authorization"], name)
					continue
				}
				// "<model>.max", which no models key names, is an OpenRouter model too: only one renders it.
				if c.models[name] != "openrouter" && c.models[name] != "selfhosted" && !slices.Contains(c.levels, name) {
					assert.NotEqual(t, openrouterAuthorization, policies["authorization"], "%s is not an OpenRouter model", name)
					continue
				}
				assert.Equal(t, openrouterAuthorization, policies["authorization"], name)
				assert.Equal(t, wantExpression, at(t, m.obj, "spec", "policies", "authorization", "policy", "matchExpressions", 0), name)
			}
		})
	}

	t.Run("the invariants refuse the policy on another provider", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{"mock", "anthropic", "bedrock"} {
			c := caseNamed(t, name)
			docs := parseDocs(t, renderOK(t, c.args()...))
			require.Empty(t, violations(t, docs, c, releaseNS), name)
			spec, _ := find(docs, "AgentgatewayModel", "claude-opus-5-6")["spec"].(object)
			policies, _ := spec["policies"].(object)
			if policies == nil {
				policies = object{}
				spec["policies"] = policies
			}
			policies["authorization"] = openrouterAuthorization
			assert.NotEmpty(t, violations(t, docs, c, releaseNS), name)
		}
	})

	t.Run("the literal takes no value", func(t *testing.T) {
		t.Parallel()
		// No provider key can change it: the schema is closed (see also the key cases in TestOpenRouterRejections).
		for _, key := range []string{"authorization", "paths", "allowedPaths", "formats"} {
			v := goodOpenrouter()
			v.extra = "    " + key + ": {}\n"
			res := helmTemplate(t, "-f", valuesFile(t, v.render()))
			assert.NotEqual(t, 0, res.exit, key)
			assert.Empty(t, res.stdout, key)
		}
	})
}

func TestOpenRouterInvariantsDetectViolations(t *testing.T) {
	t.Parallel()
	c := caseNamed(t, "openrouter-mock-endpoint")
	good := parseDocs(t, renderOK(t, c.args()...))
	require.Empty(t, violations(t, good, c, releaseNS))

	spec := func(docs []rendered) object {
		s, _ := find(docs, "AgentgatewayModel", loadExampleFacts().sample)["spec"].(object)
		return s
	}
	policies := func(docs []rendered) object {
		p, _ := spec(docs)["policies"].(object)
		return p
	}
	entries := func(docs []rendered, list string) []any {
		l, _ := policies(docs)[list].([]any)
		return l
	}
	setMatch := func(docs []rendered, expression string) {
		policy, _ := policies(docs)["authorization"].(object)["policy"].(object)
		policy["matchExpressions"] = []any{expression}
	}
	listed := modelWithEffort(t, c)
	plain := modelWithoutEffort(t, c)
	tests := []struct {
		name   string
		mutate func(docs []rendered)
	}{
		{"a leveled ModelConfig loses its level", func(d []rendered) { setEffort(d, listed, "") }},
		{"a ModelConfig without a level gains one", func(d []rendered) { setEffort(d, plain, effortOverride) }},
		{"a leveled ModelConfig carries another level", func(d []rendered) { setEffort(d, listed, effortOverride) }},
		{"wrong provider", func(d []rendered) { spec(d)["provider"] = "OpenAI" }},
		{"the baseURL is dropped", func(d []rendered) { delete(spec(d), "baseURL") }},
		{"the baseURL points at OpenRouter", func(d []rendered) { spec(d)["baseURL"] = "https://openrouter.ai/api/v1" }},
		{"another Secret", func(d []rendered) {
			policies(d)["auth"] = object{"secretRef": object{"name": "other"}}
		}},
		{"an AWS credential block", func(d []rendered) {
			policies(d)["auth"] = object{"aws": object{"secretRef": object{"name": openrouterSecretName}}}
		}},
		{"the mock marker header", func(d []rendered) {
			policies(d)["headers"] = object{"request": object{"set": []any{object{"name": "x-drydock-via", "value": "agentgateway"}}}}
		}},
		{"a bedrock block", func(d []rendered) { spec(d)["bedrock"] = object{"region": fixtureRegion} }},
		{"finalTransformations are dropped", func(d []rendered) { delete(policies(d), "finalTransformations") }},
		{"transformations are dropped", func(d []rendered) { delete(policies(d), "transformations") }},
		{"an entry is dropped from transformations", func(d []rendered) {
			policies(d)["transformations"] = entries(d, "transformations")[:5]
		}},
		{"an entry is dropped from finalTransformations", func(d []rendered) {
			policies(d)["finalTransformations"] = entries(d, "finalTransformations")[1:]
		}},
		{"an entry is added", func(d []rendered) {
			policies(d)["transformations"] = append(entries(d, "transformations"), object{"field": "stream", "expression": "true"})
		}},
		{"the entries are reordered", func(d []rendered) {
			l := entries(d, "finalTransformations")
			l[0], l[1] = l[1], l[0]
		}},
		{"the slug changes", func(d []rendered) {
			entries(d, "transformations")[0].(object)["expression"] = `"deepseek/other"`
		}},
		{"failover between the listed hosts is turned off", func(d []rendered) {
			e := entries(d, "finalTransformations")[1].(object)
			e["expression"] = strings.Replace(e["expression"].(string), `"allow_fallbacks":true`, `"allow_fallbacks":false`, 1)
		}},
		{"zero data retention is dropped", func(d []rendered) {
			e := entries(d, "transformations")[1].(object)
			e["expression"] = strings.Replace(e["expression"].(string), `,"zdr":true`, "", 1)
		}},
		{"a host is added", func(d []rendered) {
			e := entries(d, "transformations")[1].(object)
			e["expression"] = strings.Replace(e["expression"].(string), `"only":[`, `"only":["evil-host",`, 1)
		}},
		{"a neutralised key is no longer null", func(d []rendered) {
			entries(d, "transformations")[4].(object)["expression"] = `["web"]`
		}},
		{"another policy appears", func(d []rendered) { policies(d)["promptGuard"] = object{} }},
		{"authorization is dropped", func(d []rendered) { delete(policies(d), "authorization") }},
		{"authorization is empty", func(d []rendered) { policies(d)["authorization"] = object{} }},
		{"authorization denies", func(d []rendered) { policies(d)["authorization"].(object)["action"] = "Deny" }},
		{"authorization is only required", func(d []rendered) { policies(d)["authorization"].(object)["action"] = "Require" }},
		{"authorization admits another path", func(d []rendered) { setMatch(d, `request.path == "/v1/messages"`) }},
		{"authorization admits a path prefix", func(d []rendered) {
			setMatch(d, `request.method == "POST" && request.path.startsWith("/v1/")`)
		}},
		{"authorization admits any method", func(d []rendered) { setMatch(d, `request.path == "/v1/chat/completions"`) }},
		{"authorization admits GET", func(d []rendered) {
			setMatch(d, `request.method == "GET" && request.path == "/v1/chat/completions"`)
		}},
		{"authorization admits everything", func(d []rendered) { setMatch(d, `true`) }},
		{"authorization gains a second expression", func(d []rendered) {
			match := policies(d)["authorization"].(object)["policy"].(object)
			match["matchExpressions"] = append(match["matchExpressions"].([]any), `request.path == "/v1/messages"`)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			docs := clone(t, good)
			tt.mutate(docs)
			assert.NotEmpty(t, violations(t, docs, c, releaseNS))
		})
	}

	t.Run("a mock endpoint in the plain case", func(t *testing.T) {
		t.Parallel()
		plain := caseNamed(t, "openrouter")
		docs := parseDocs(t, renderOK(t, plain.args()...))
		require.Empty(t, violations(t, docs, plain, releaseNS))
		assert.NotEmpty(t, violations(t, good, plain, releaseNS), "the plain case wants no baseURL")
	})
}

// openrouterValues is a complete openrouter provider with one model using it. Each part can be
// replaced to build a case.
type openrouterValues struct {
	ref, hosts, ids, extra string
}

func goodOpenrouter() openrouterValues {
	return openrouterValues{
		ref:   "    secretRef:\n      name: openrouter-api-key\n",
		hosts: "    hosts: [deepinfra]\n",
		ids:   "    modelIds:\n      deepseek-v4-1-flash: deepseek/deepseek-v4.1-flash\n",
	}
}

func (v openrouterValues) render() string {
	return "providers:\n  openrouter:\n    type: openrouter\n" + v.ref + v.hosts + v.ids + v.extra +
		"models:\n  deepseek-v4-1-flash:\n    provider: openrouter\n"
}

func slugValue(slug string) string {
	return "    modelIds:\n      deepseek-v4-1-flash: " + slug + "\n"
}

func hostsValue(hosts string) string {
	return "    hosts: " + hosts + "\n"
}

// badSlugs and badHosts are values neither the schema nor drydock.validate may accept: each could move
// routing out of the fixed object or close the CEL string literal it is placed in.
var (
	badSlugs = []struct{ name, yaml, raw string }{
		{"a slug with no slash", `vendorname`, "vendorname"},
		{"a slug with a colon variant", `deepseek/deepseek-v4.1-flash:online`, "deepseek-v4.1-flash:online"},
		{"a slug starting with @", `'@preset/mine'`, "@preset/mine"},
		{"a slug with an uppercase letter", `DeepSeek/deepseek-v4.1-flash`, "DeepSeek/deepseek-v4.1-flash"},
		{"a slug with a double quote", `'deepseek/a"b'`, `deepseek/a"b`},
		{"a slug with a space", `'deepseek/a b'`, "deepseek/a b"},
		{"a slug with a backslash", `'deepseek/a\b'`, `deepseek/a\b`},
		{"a slug of 129 characters", "a/" + strings.Repeat("b", 127), "a/" + strings.Repeat("b", 127)},
	}
	badHosts = []struct{ name, yaml, raw string }{
		{"a host with an uppercase letter", `[Deepinfra]`, "Deepinfra"},
		{"a host with a double quote", `['a"b']`, `a"b`},
		{"a host with a space", `['a b']`, "a b"},
		{"a host with a backslash", `['a\b']`, `a\b`},
		{"a host with a leading slash", `[/deepinfra]`, "/deepinfra"},
		{"a host with a trailing slash", `[deepinfra/]`, "deepinfra/"},
		{"a host of 65 characters", "[" + strings.Repeat("a", 65) + "]", strings.Repeat("a", 65)},
		{"an empty host", `['']`, ""},
	}
	badEndpoints = []struct{ name, url string }{
		{"the OpenRouter API", "https://openrouter.ai/api/v1"},
		{"the mock without the path", "http://mock-llm.drydock-inference.svc.cluster.local:8080"},
		{"another in-cluster host", "http://other.drydock-inference.svc.cluster.local:8080/api/v1"},
		{"the mock on another port", "http://mock-llm.drydock-inference.svc.cluster.local:9090/api/v1"},
		{"the mock over https", "https://mock-llm.drydock-inference.svc.cluster.local:8080/api/v1"},
		{"user information", "http://user:CANARY@mock-llm.drydock-inference.svc.cluster.local:8080/api/v1"},
		{"a query", "http://mock-llm.drydock-inference.svc.cluster.local:8080/api/v1?x=CANARY"},
		{"a lookalike suffix", "http://mock-llm.drydock-inference.svc.cluster.local.example.test:8080/api/v1"},
	}
)

func TestOpenRouterRejections(t *testing.T) {
	t.Parallel()
	const canary = "CANARY-not-a-real-key-0123"
	good := goodOpenrouter()
	manyHosts := func(n int) string {
		hosts := make([]string, n)
		for i := range hosts {
			hosts[i] = "host-" + strconv.Itoa(i)
		}
		return "[" + strings.Join(hosts, ", ") + "]"
	}
	with := func(f func(v *openrouterValues)) string {
		v := good
		f(&v)
		return v.render()
	}
	const (
		refLine       = "    secretRef:\n      name: s\n"
		anthropicHead = "providers:\n  a:\n    type: anthropic\n"
	)
	tests := []struct {
		name    string
		values  string
		wantErr string
	}{
		{"without secretRef", with(func(v *openrouterValues) { v.ref = "" }), "missing property 'secretRef'"},
		{"without modelIds", with(func(v *openrouterValues) { v.ids = "" }), "missing property 'modelIds'"},
		{"without hosts", with(func(v *openrouterValues) { v.hosts = "" }), "missing property 'hosts'"},
		{"empty modelIds", with(func(v *openrouterValues) { v.ids = "    modelIds: {}\n" }), "modelIds"},
		{"empty hosts", with(func(v *openrouterValues) { v.hosts = hostsValue("[]") }), "/providers/openrouter/hosts"},
		{"33 hosts", with(func(v *openrouterValues) { v.hosts = hostsValue(manyHosts(33)) }), "/providers/openrouter/hosts"},
		{"duplicate hosts", with(func(v *openrouterValues) { v.hosts = hostsValue("[deepinfra, deepinfra]") }), "/providers/openrouter/hosts"},
		{"hosts that is a string", with(func(v *openrouterValues) { v.hosts = hostsValue("deepinfra") }), "/providers/openrouter/hosts"},
		{"a host that is a number", with(func(v *openrouterValues) { v.hosts = hostsValue("[5]") }), "/providers/openrouter/hosts"},
		{"region", with(func(v *openrouterValues) { v.extra = "    region: us-east-1\n" }), "'not' failed"},
		{
			"a model with no modelIds entry",
			good.render() + "  glm-5-3-flash:\n    provider: openrouter\n",
			"models.glm-5-3-flash",
		},
		{"hosts on a mock provider", "providers:\n  mock:\n    type: mock\n" + hostsValue("[deepinfra]"), "/providers/mock"},
		{"hosts on an anthropic provider", anthropicHead + refLine + hostsValue("[deepinfra]"), "/providers/a"},
		{
			"hosts on a bedrock provider",
			"providers:\n  b:\n    type: bedrock\n" + refLine + "    region: us-east-1\n" + good.ids + hostsValue("[deepinfra]"),
			"/providers/b",
		},
	}
	for _, h := range badHosts {
		tests = append(tests, struct{ name, values, wantErr string }{
			h.name, with(func(v *openrouterValues) { v.hosts = hostsValue(h.yaml) }), "/providers/openrouter/hosts",
		})
	}
	for _, sl := range badSlugs {
		tests = append(tests, struct{ name, values, wantErr string }{
			sl.name, with(func(v *openrouterValues) { v.ids = slugValue(sl.yaml) }), "/providers/openrouter/modelIds",
		})
	}
	tests = append(tests, struct{ name, values, wantErr string }{
		"an empty slug", with(func(v *openrouterValues) { v.ids = slugValue("''") }), "/providers/openrouter/modelIds",
	})
	for _, e := range badEndpoints {
		tests = append(tests, struct{ name, values, wantErr string }{
			"a baseURL of " + e.name, with(func(v *openrouterValues) { v.extra = "    baseURL: " + e.url + "\n" }), "baseURL",
		})
	}
	for _, key := range []string{"apiKey", "key", "token", "authorization"} {
		tests = append(tests, struct{ name, values, wantErr string }{
			"the key " + key + " under a provider", with(func(v *openrouterValues) { v.extra = "    " + key + ": " + canary + "\n" }), key,
		})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, "-f", valuesFile(t, tt.values))
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
			assert.NotContains(t, res.stdout+res.stderr, canary, "a rejected credential is never echoed")
		})
	}

	t.Run("the profile with a hostile override", func(t *testing.T) {
		t.Parallel()
		hostile := loadExampleFacts().chat[0]
		res := helmTemplate(t, append(openrouterArgs(), "--set-string", "providers.openrouter.modelIds."+hostile+"=z-ai/glm:online")...)
		assert.NotEqual(t, 0, res.exit, "must be rejected")
		assert.Empty(t, res.stdout)
		assert.Contains(t, res.stderr, "/providers/openrouter/modelIds")
	})
}

// TestOpenRouterTemplateValidation covers the rules drydock.validate enforces when the schema is
// bypassed, so --skip-schema-validation cannot put an unvetted string into a CEL literal. Helm's own
// schema messages quote a rejected value; drydock's never do.
func TestOpenRouterTemplateValidation(t *testing.T) {
	t.Parallel()
	good := goodOpenrouter()
	const (
		hostsMsg = "providers.openrouter.hosts: must list 1 to 32 OpenRouter provider slugs or endpoint tags"
		dupMsg   = "providers.openrouter.hosts: must not list a host more than once"
		slugMsg  = "providers.openrouter.modelIds.deepseek-v4-1-flash: not a valid OpenRouter model slug"
		urlMsg   = "providers.openrouter.baseURL: an openrouter provider accepts only the in-cluster mock endpoint"
	)
	type tcase struct {
		name    string
		values  string
		wantErr string
		leak    string // a value the message must not contain; empty skips the check
	}
	var tests []tcase
	for _, sl := range badSlugs {
		v := good
		v.ids = slugValue(sl.yaml)
		tests = append(tests, tcase{sl.name, v.render(), slugMsg, sl.raw})
	}
	for _, h := range badHosts {
		v := good
		v.hosts = hostsValue(h.yaml)
		tests = append(tests, tcase{h.name, v.render(), hostsMsg, h.raw})
	}
	for _, e := range badEndpoints {
		v := good
		v.extra = "    baseURL: " + e.url + "\n"
		tests = append(tests, tcase{"a baseURL of " + e.name, v.render(), urlMsg, e.url})
	}
	empty := good
	empty.ids = slugValue("''")
	noHosts := good
	noHosts.hosts = hostsValue("[]")
	notList := good
	notList.hosts = hostsValue("deepinfra")
	notString := good
	notString.hosts = hostsValue("[5]")
	missing := good
	missing.hosts = ""
	more := good
	more.hosts = hostsValue("[" + strings.TrimSuffix(strings.Repeat("h, ", 33), ", ") + "]")
	dup := good
	dup.hosts = hostsValue("[deepinfra, deepinfra]")
	dupApart := good
	dupApart.hosts = hostsValue("[deepinfra, fireworks, deepinfra]")
	tests = append(tests,
		tcase{"an empty slug", empty.render(), "models.deepseek-v4-1-flash: provider \"openrouter\" has no modelIds entry for it; add its OpenRouter model slug (docs/openrouter.md)", ""},
		tcase{"no hosts", missing.render(), hostsMsg, ""},
		tcase{"an empty host list", noHosts.render(), hostsMsg, ""},
		tcase{"33 hosts", more.render(), hostsMsg, ""},
		tcase{"a host listed twice in a row", dup.render(), dupMsg, "deepinfra"},
		tcase{"a host listed twice apart", dupApart.render(), dupMsg, "deepinfra"},
		tcase{"hosts that is a string", notList.render(), hostsMsg, "deepinfra"},
		tcase{"a host that is a number", notString.render(), hostsMsg, ""},
		tcase{
			"a model with no modelIds entry",
			good.render() + "  glm-5-3-flash:\n    provider: openrouter\n",
			"models.glm-5-3-flash: provider \"openrouter\" has no modelIds entry for it; add its OpenRouter model slug (docs/openrouter.md)",
			"",
		},
	)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, "--skip-schema-validation", "-f", valuesFile(t, tt.values))
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
			if tt.leak != "" {
				assert.NotContains(t, res.stderr, tt.leak, "a rejected value is never echoed")
			}
		})
	}

	t.Run("the valid profile renders the same with the schema skipped", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, renderOK(t, openrouterArgs()...), renderOK(t, append([]string{"--skip-schema-validation"}, openrouterArgs()...)...))
	})
	t.Run("distinct hosts render in order with the schema skipped", func(t *testing.T) {
		t.Parallel()
		v := good
		v.hosts = hostsValue("[deepinfra, fireworks, deepinfra/fp4]")
		out := renderOK(t, "--skip-schema-validation", "-f", valuesFile(t, v.render()))
		assert.Contains(t, out, `"only":["deepinfra","fireworks","deepinfra/fp4"],"allow_fallbacks":true`)
	})
	t.Run("the mock endpoint follows the release namespace", func(t *testing.T) {
		t.Parallel()
		args := append([]string{"--skip-schema-validation", "--namespace", "other"}, openrouterArgs()...)
		res := helmTemplate(t, append(args, "-f", fixture("openrouter-mock-endpoint"))...)
		assert.NotEqual(t, 0, res.exit, "the fixture names drydock-inference, which is not this release's namespace")
		assert.Contains(t, res.stderr, urlMsg)
	})
	t.Run("a provider no model uses is not checked at render time", func(t *testing.T) {
		t.Parallel()
		v := good
		v.hosts = hostsValue("['a b']")
		renderOK(t, "--skip-schema-validation", "-f", valuesFile(t, strings.Split(v.render(), "models:\n")[0]))
	})
}

// TestOpenRouterBoundaries renders the largest values the schema allows, and the nested endpoint tags
// OpenRouter uses, so a limit that is one off in either direction shows up.
func TestOpenRouterBoundaries(t *testing.T) {
	t.Parallel()
	good := goodOpenrouter()
	t.Run("32 hosts", func(t *testing.T) {
		t.Parallel()
		hosts := make([]string, 32)
		for i := range hosts {
			hosts[i] = "host-" + strconv.Itoa(i)
		}
		v := good
		v.hosts = hostsValue("[" + strings.Join(hosts, ", ") + "]")
		for _, skip := range []bool{false, true} {
			args := []string{"-f", valuesFile(t, v.render())}
			if skip {
				args = append(args, "--skip-schema-validation")
			}
			out := renderOK(t, args...)
			assert.Contains(t, out, `"host-0","host-1"`)
			assert.Contains(t, out, `"host-31"],"allow_fallbacks":true`)
		}
	})
	t.Run("a host of 64 characters and an endpoint tag", func(t *testing.T) {
		t.Parallel()
		long := "a" + strings.Repeat("b", 63)
		v := good
		v.hosts = hostsValue("[" + long + ", deepinfra/fp4, amazon-bedrock, parasail/fp4.2]")
		out := renderOK(t, "-f", valuesFile(t, v.render()))
		assert.Contains(t, out, `"only":["`+long+`","deepinfra/fp4","amazon-bedrock","parasail/fp4.2"]`)
	})
	t.Run("a slug of 128 characters", func(t *testing.T) {
		t.Parallel()
		slug := "a/" + strings.Repeat("b", 126)
		require.Len(t, slug, 128)
		v := good
		v.ids = slugValue(slug)
		assert.Contains(t, renderOK(t, "-f", valuesFile(t, v.render())), `expression: '"`+slug+`"'`)
	})
	t.Run("a slug with dots and digits", func(t *testing.T) {
		t.Parallel()
		v := good
		v.ids = slugValue("moonshotai/kimi-k3.1-pro")
		assert.Contains(t, renderOK(t, "-f", valuesFile(t, v.render())), `expression: '"moonshotai/kimi-k3.1-pro"'`)
	})
}

// TestOpenRouterFilesHoldNoPrivateFact keeps the profile and its fixture to the rules below: the
// profile carries no baseURL and no region, and the fixture only the mock endpoint, so a values file
// cannot redirect the key and nothing in the tree is an account fact.
func TestOpenRouterFilesHoldNoPrivateFact(t *testing.T) {
	t.Parallel()
	read := func(t *testing.T, path string) (object, string) {
		t.Helper()
		data, err := os.ReadFile(path) //nolint:gosec // repo file
		require.NoError(t, err)
		var doc object
		require.NoError(t, yaml.Unmarshal(data, &doc))
		return doc, string(data)
	}
	t.Run("the profile", func(t *testing.T) {
		doc, text := read(t, overlay("openrouter"))
		assert.Equal(t, object{"providers": object{"openrouter": object{
			"type": "openrouter", "secretRef": object{"name": openrouterSecretName},
		}}}, doc, "wiring only: the provider type and its Secret")
		assert.False(t, accountLike.MatchString(text))
		assert.False(t, tokenLike.MatchString(text), "no key-shaped value")
		assert.NotContains(t, text, "sk-or-")
	})
	t.Run("the example", func(t *testing.T) {
		doc, text := read(t, exampleDeploymentPath())
		provider, _ := at2(doc, "providers", "openrouter").(object)
		require.NotNil(t, provider)
		for _, key := range []string{"baseURL", "region", "type", "secretRef"} {
			assert.NotContains(t, provider, key)
		}
		assert.False(t, accountLike.MatchString(text))
		assert.False(t, tokenLike.MatchString(text), "no key-shaped value")
		assert.NotContains(t, text, "sk-or-")
		facts := loadExampleFacts()
		models, _ := doc["models"].(object)
		for _, name := range facts.chat {
			want := object{"provider": "openrouter"}
			if effort, ok := facts.efforts[name]; ok {
				want["reasoningEffort"] = effort
			}
			assert.Equal(t, want, models[name], name)
		}
		assert.Equal(t, object{"provider": "openrouter", "api": "decisions"}, models[facts.decisionModel])
		assert.Equal(t, object{"decisionModel": facts.decisionModel}, doc["orchestration"])
		assert.Equal(t, object{"sample": object{"models": []any{object{"use": facts.sample}}}}, doc["agents"])
	})
	t.Run("the fixture", func(t *testing.T) {
		doc, text := read(t, fixture("openrouter-mock-endpoint"))
		assert.Equal(t, object{"providers": object{"openrouter": object{"baseURL": openrouterMockURL(releaseNS)}}}, doc)
		assert.False(t, accountLike.MatchString(text))
	})
	t.Run("no profile file touches the agents", func(t *testing.T) {
		for _, name := range []string{"mock", "anthropic", "bedrock", "openrouter"} {
			doc, _ := read(t, overlay(name))
			assert.NotContains(t, doc, "agents", name)
		}
	})
	t.Run("only the mock file declares a decision model", func(t *testing.T) {
		for _, name := range []string{"mock", "anthropic", "bedrock", "openrouter"} {
			doc, _ := read(t, overlay(name))
			orchestration, _ := doc["orchestration"].(object)
			models, _ := doc["models"].(object)
			if name != "mock" {
				assert.Empty(t, orchestration, name)
				assert.NotContains(t, models, "jev-1-14", name)
				continue
			}
			assert.Equal(t, object{"decisionModel": "jev-1-14"}, orchestration, name)
			assert.Equal(t, "decisions", at2(models, "jev-1-14", "api"), name)
		}
	})
}

// privateFactViolations lists how a committed profile or fixture carries what only the private file
// may carry: a region, a model ID, a base URL, or anything but the synthetic values.
func privateFactViolations(name string, doc object, fixtureFile bool) []string {
	var bad []string
	provider, _ := at2(doc, "providers", "bedrock").(object)
	if !fixtureFile {
		for _, key := range []string{"region", "modelIds", "baseURL"} {
			if _, ok := provider[key]; ok {
				bad = append(bad, name+" holds "+key)
			}
		}
		return bad
	}
	if r, _ := provider["region"].(string); r != fixtureRegion {
		bad = append(bad, name+" region is not the synthetic one")
	}
	if u, ok := provider["baseURL"].(string); ok && u != fixtureMockURL {
		bad = append(bad, name+" baseURL is not the in-cluster mock")
	}
	ids, _ := provider["modelIds"].(object)
	if len(ids) != len(allModels) {
		bad = append(bad, name+" does not map exactly the three models")
	}
	for model, id := range ids {
		if id != fixtureModelID(model) {
			bad = append(bad, name+" ID for "+model+" is not the synthetic one")
		}
	}
	return bad
}

var accountLike = regexp.MustCompile(`\b[0-9]{12}\b|arn:aws`)

func TestPrivateFactsGuard(t *testing.T) {
	t.Parallel()
	load := func(t *testing.T, path string) (object, string) {
		t.Helper()
		data, err := os.ReadFile(path) //nolint:gosec // repo file
		require.NoError(t, err)
		var doc object
		require.NoError(t, yaml.Unmarshal(data, &doc))
		return doc, string(data)
	}

	t.Run("the profile holds no private fact", func(t *testing.T) {
		doc, text := load(t, overlay("bedrock"))
		assert.Empty(t, privateFactViolations("profile", doc, false))
		assert.False(t, accountLike.MatchString(text))
	})
	for _, name := range []string{"bedrock", "bedrock-mock-endpoint"} {
		t.Run("fixture "+name+" holds only synthetic values", func(t *testing.T) {
			doc, text := load(t, fixture(name))
			assert.Empty(t, privateFactViolations(name, doc, true))
			assert.False(t, accountLike.MatchString(text), "no ARN and no account ID")
			for _, id := range collectStrings(at2(doc, "providers", "bedrock", "modelIds")) {
				assert.Contains(t, id, "anthropic.claude")
				assert.Contains(t, id, "example")
			}
		})
	}

	t.Run("the guard fires", func(t *testing.T) {
		withKey := func(key string, v any) object {
			return object{"providers": object{"bedrock": object{"type": "bedrock", key: v}}}
		}
		for _, key := range []string{"region", "modelIds", "baseURL"} {
			assert.NotEmpty(t, privateFactViolations("p", withKey(key, "x"), false), key)
		}
		assert.NotEmpty(t, privateFactViolations("f", withKey("region", "eu-west-1"), true))
		assert.NotEmpty(t, privateFactViolations("f", object{"providers": object{"bedrock": object{
			"region": fixtureRegion, "modelIds": object{
				"claude-opus-5-6": "us.anthropic.claude-sonnet-4-5-v1:0", "claude-sonnet-5-5": fixtureModelID("claude-sonnet-5-5"), "claude-haiku-5-5": fixtureModelID("claude-haiku-5-5"),
			},
		}}}, true))
		assert.NotEmpty(t, privateFactViolations("f", object{"providers": object{"bedrock": object{
			"region": fixtureRegion, "baseURL": "https://bedrock-runtime.us-east-1.amazonaws.com", "modelIds": object{},
		}}}, true))
		assert.True(t, accountLike.MatchString("arn:aws:iam::"+strings.Repeat("7", 12)+":role/x"))
		assert.True(t, accountLike.MatchString("account "+strings.Repeat("7", 12)))
		assert.False(t, accountLike.MatchString("us.anthropic.claude-example-opus-v1:0"))
	})
}

func TestAgentOutputSchema(t *testing.T) {
	t.Parallel()

	const portableStrictSchema = `{
		"$defs": {
			"entry": {
				"type": "object",
				"additionalProperties": false,
				"required": ["code", "score", "note"],
				"properties": {
					"code": {"type": "integer", "enum": [0, 1, 2, 100, 1000000]},
					"score": {"type": "number", "const": 1.5},
					"note": {"type": "string"}
				}
			}
		},
		"type": "object",
		"additionalProperties": false,
		"required": ["ok", "entries", "summary"],
		"properties": {
			"ok": {"type": "boolean"},
			"entries": {
				"type": "array",
				"items": {"$ref": "#/$defs/entry"}
			},
			"summary": {"type": "string"}
		}
	}`

	extractRenderedOutputSchema := func(t *testing.T, manifest, agentName string) (json.RawMessage, *bool) {
		t.Helper()
		type agentDoc struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				OutputSchema       json.RawMessage `json:"outputSchema"`
				OutputSchemaStrict *bool           `json:"outputSchemaStrict"`
			} `json:"spec"`
		}
		for _, part := range docSplit.Split(manifest, -1) {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			jsonDoc, err := yaml.YAMLToJSONStrict([]byte(part))
			require.NoError(t, err, part)
			if string(bytes.TrimSpace(jsonDoc)) == "null" {
				continue
			}
			var doc agentDoc
			require.NoError(t, json.Unmarshal(jsonDoc, &doc), string(jsonDoc))
			if doc.Kind == "AgentTemplate" && doc.Metadata.Name == agentName {
				return doc.Spec.OutputSchema, doc.Spec.OutputSchemaStrict
			}
		}
		require.Failf(t, "agent missing from rendered manifest", "%s", agentName)
		return nil, nil
	}

	schemaBytes, err := os.ReadFile(filepath.Join(chartDir, "values.schema.json")) //nolint:gosec // repo file
	require.NoError(t, err)
	valuesSchema, err := outputschema.CompileValuesSchema(schemaBytes)
	require.NoError(t, err)

	defaultValuesBytes, err := os.ReadFile(filepath.Join(chartDir, "values.yaml")) //nolint:gosec // repo file
	require.NoError(t, err)

	mergeDefaultValues := func(t *testing.T, agentName string, agent map[string]any) []byte {
		t.Helper()
		var base map[string]any
		require.NoError(t, yaml.Unmarshal(defaultValuesBytes, &base))
		agents, ok := base["agents"].(map[string]any)
		require.True(t, ok)
		agents[agentName] = agent
		raw, err := json.Marshal(base)
		require.NoError(t, err)
		return raw
	}

	baseAgent := func(extra map[string]any) map[string]any {
		a := map[string]any{
			"harness": "kagent",
			"models":  []any{map[string]any{"use": "claude-haiku-5-5"}},
			"prompt":  map[string]any{"text": "Return JSON."},
		}
		for k, v := range extra {
			a[k] = v
		}
		return a
	}

	t.Run("values.schema.json validates merged overlays hermetically", func(t *testing.T) {
		t.Parallel()
		validCases := []struct {
			name  string
			extra map[string]any
		}{
			{"omitted output schema", nil},
			{"outputSchemaJSON only", map[string]any{"outputSchemaJSON": portableStrictSchema}},
			{"outputSchemaStrict true", map[string]any{"outputSchemaJSON": portableStrictSchema, "outputSchemaStrict": true}},
			{"outputSchemaStrict false", map[string]any{"outputSchemaJSON": portableStrictSchema, "outputSchemaStrict": false}},
		}
		for _, tc := range validCases {
			t.Run("valid/"+tc.name, func(t *testing.T) {
				t.Parallel()
				merged := mergeDefaultValues(t, "structured", baseAgent(tc.extra))
				assert.NoError(t, outputschema.ValidateJSON(valuesSchema, merged))
			})
		}

		oversized := `{"type":"object","description":"` + strings.Repeat("x", outputschema.MaxBytes) + `"}`
		invalidCases := []struct {
			name  string
			extra map[string]any
		}{
			{"strict true without schema", map[string]any{"outputSchemaStrict": true}},
			{"strict false without schema", map[string]any{"outputSchemaStrict": false}},
			{"schema too short", map[string]any{"outputSchemaJSON": "{}"}},
			{"schema too long", map[string]any{"outputSchemaJSON": oversized}},
			{"schema non-string", map[string]any{"outputSchemaJSON": 123}},
			{"strict non-boolean", map[string]any{"outputSchemaJSON": portableStrictSchema, "outputSchemaStrict": "true"}},
		}
		for _, tc := range invalidCases {
			t.Run("invalid/"+tc.name, func(t *testing.T) {
				t.Parallel()
				merged := mergeDefaultValues(t, "structured", baseAgent(tc.extra))
				assert.Error(t, outputschema.ValidateJSON(valuesSchema, merged))
			})
		}
	})

	t.Run("plain helm rendering", func(t *testing.T) {
		t.Parallel()
		renderCases := []struct {
			name       string
			strict     *bool
			wantStrict bool
		}{
			{"schema without outputSchemaStrict", nil, false},
			{"schema with outputSchemaStrict true", new(true), true},
			{"schema with outputSchemaStrict false", new(false), true},
		}
		for _, tc := range renderCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				extra := map[string]any{"outputSchemaJSON": portableStrictSchema}
				if tc.strict != nil {
					extra["outputSchemaStrict"] = *tc.strict
				}
				data, err := yaml.Marshal(object{"agents": object{"structured": baseAgent(extra)}})
				require.NoError(t, err)

				manifest := renderOK(t, "-f", valuesFile(t, string(data)))
				renderedJSON, strictVal := extractRenderedOutputSchema(t, manifest, "structured")
				require.NotEmpty(t, renderedJSON, "outputSchema must render")
				assert.NotContains(t, manifest, "1e+06", "1000000 must render without scientific notation")

				eq, err := outputschema.EqualJSON([]byte(portableStrictSchema), renderedJSON)
				require.NoError(t, err)
				assert.True(t, eq, "rendered outputSchema must preserve exact JSON structure and numbers")

				compiled, err := outputschema.Compile(renderedJSON)
				require.NoError(t, err)
				assert.NoError(t, outputschema.ValidateJSON(compiled, []byte(
					`{"ok":true,"entries":[{"code":1000000,"score":1.5,"note":"ok"}],"summary":"done"}`,
				)))

				assert.Equal(t, tc.wantStrict, strictVal != nil)
				if tc.wantStrict {
					assert.Equal(t, *tc.strict, *strictVal)
				}

				sampleSchema, sampleStrict := extractRenderedOutputSchema(t, manifest, "sample")
				assert.Empty(t, sampleSchema)
				assert.Nil(t, sampleStrict)
			})
		}
	})

	// Canonical JSON flow-mapping rendering via fromJson -> checkOutputSchemaNumbers -> mustToJson
	// preserves valid RFC 8259 constructs (\/, UTF-16 surrogates, duplicate keys,
	// "<no value>", "<<" keys, \r\n/\t formatting, \u0085/\u2028/\u2029, and exact
	// safe integers up to ±(2^53-1)) while producing strict YAML accepted by YAMLToJSONStrict.
	t.Run("preserves special JSON constructs merge keys whitespace and exact safe numbers", func(t *testing.T) {
		t.Parallel()
		const rawSchema = "{\r\n\t\"type\": \"object\",\r\n\t\"type\": \"object\",\r\n\t\"additionalProperties\": false,\r\n\t\"required\": [\"<<\", \"mid\", \"sep\", \"url\", \"emoji\", \"small\", \"frac\", \"maxSafe\", \"minSafe\"],\r\n\t\"properties\": {\r\n\t\t\"<<\": {\"type\": \"string\", \"const\": \"<no value>\"},\r\n\t\t\"mid\": {\"type\": \"string\", \"const\": \"abc<no value>xyz\"},\r\n\t\t\"sep\": {\"type\": \"string\", \"const\": \"a\u0085b\u2028c\u2029d\"},\r\n\t\t\"url\": {\"type\": \"string\", \"const\": \"https:\\/\\/example.com\\/a\\/b\"},\r\n\t\t\"emoji\": {\"type\": \"string\", \"const\": \"\\uD83D\\uDE00\"},\r\n\t\t\"small\": {\"type\": \"integer\", \"enum\": [0, 1, 2, 100, 1000000]},\r\n\t\t\"frac\": {\"type\": \"number\", \"const\": 1.5},\r\n\t\t\"maxSafe\": {\"type\": \"integer\", \"const\": 9007199254740991},\r\n\t\t\"minSafe\": {\"type\": \"integer\", \"const\": -9007199254740991}\r\n\t}\r\n}"
		const wantSchema = `{"type":"object","additionalProperties":false,"required":["<<","mid","sep","url","emoji","small","frac","maxSafe","minSafe"],"properties":{"<<":{"type":"string","const":"<no value>"},"mid":{"type":"string","const":"abc<no value>xyz"},"sep":{"type":"string","const":"a\u0085b\u2028c\u2029d"},"url":{"type":"string","const":"https://example.com/a/b"},"emoji":{"type":"string","const":"😀"},"small":{"type":"integer","enum":[0,1,2,100,1000000]},"frac":{"type":"number","const":1.5},"maxSafe":{"type":"integer","const":9007199254740991},"minSafe":{"type":"integer","const":-9007199254740991}}}`

		// Marshal the values overlay as JSON and escape U+0085 (Go's json.Marshal
		// escapes U+2028/U+2029 but leaves U+0085 raw, which Helm's YAML 1.1
		// values loader folds as a line break) so Helm receives the exact bytes.
		data, err := json.Marshal(object{"agents": object{
			"edge": baseAgent(map[string]any{"outputSchemaJSON": rawSchema, "outputSchemaStrict": true}),
		}})
		require.NoError(t, err)
		overlayText := strings.ReplaceAll(string(data), "\u0085", `\u0085`)
		manifest := renderOK(t, "-f", valuesFile(t, overlayText))

		renderedJSON, strictVal := extractRenderedOutputSchema(t, manifest, "edge")
		require.NotEmpty(t, renderedJSON)
		require.NotNil(t, strictVal)
		assert.True(t, *strictVal)
		eqYAML, err := outputschema.EqualJSON([]byte(wantSchema), renderedJSON)
		require.NoError(t, err)
		assert.True(t, eqYAML, "YAMLToJSONStrict-decoded outputSchema must preserve exact strings, keys, and safe integers")

		compiled, err := outputschema.Compile(renderedJSON)
		require.NoError(t, err)
		assert.NoError(t, outputschema.ValidateJSON(compiled, []byte(
			`{"<<":"<no value>","mid":"abc<no value>xyz","sep":"a\u0085b\u2028c\u2029d","url":"https://example.com/a/b","emoji":"😀","small":1000000,"frac":1.5,"maxSafe":9007199254740991,"minSafe":-9007199254740991}`,
		)))

		// Verify 1.0 normalizes cleanly to 1 with identical CanonicalSHA256
		// (matching kagent v1.1.1's float64 JSON canonicalization).
		const floatOneSchema = `{"type":"object","properties":{"v":{"type":"number","const":1.0}}}`
		const wantFloatOne = `{"type":"object","properties":{"v":{"type":"number","const":1}}}`
		floatData, err := yaml.Marshal(object{"agents": object{
			"floatone": baseAgent(map[string]any{"outputSchemaJSON": floatOneSchema}),
		}})
		require.NoError(t, err)
		floatManifest := renderOK(t, "-f", valuesFile(t, string(floatData)))
		floatRendered, _ := extractRenderedOutputSchema(t, floatManifest, "floatone")
		require.NotEmpty(t, floatRendered)
		eqNorm, err := outputschema.EqualJSON([]byte(wantFloatOne), floatRendered)
		require.NoError(t, err)
		assert.True(t, eqNorm, "1.0 must normalize to 1")
		inSHA, err := outputschema.CanonicalSHA256([]byte(floatOneSchema))
		require.NoError(t, err)
		outSHA, err := outputschema.CanonicalSHA256(floatRendered)
		require.NoError(t, err)
		assert.Equal(t, inSHA, outSHA)
	})

	t.Run("rejections across schema template and standalone render", func(t *testing.T) {
		t.Parallel()
		const sentinel = "DRYDOCK-SCHEMA-CANARY-SECRET-9876"
		oversized := `{"type":"object","description":"` + strings.Repeat("a", outputschema.MaxBytes) + `"}`
		multibyteOverBytes := `{"type":"object","description":"` + strings.Repeat("é", 20000) + `"}`
		require.LessOrEqual(t, utf8.RuneCountInString(multibyteOverBytes), outputschema.MaxBytes)
		require.Greater(t, len(multibyteOverBytes), outputschema.MaxBytes)

		agentYAML := func(fields string) string {
			return "agents:\n  zeta:\n    harness: kagent\n    models:\n      - use: claude-haiku-5-5\n    prompt:\n      text: hi\n" + fields
		}
		tests := []struct {
			name        string
			fields      string
			wantSkipErr string
			checkLeak   bool
		}{
			{"null outputSchemaJSON", "    outputSchemaJSON: null\n", "agents.zeta.outputSchemaJSON: must be a JSON string", false},
			{"empty object", "    outputSchemaJSON: '{}'\n", "agents.zeta.outputSchemaJSON: length must be between 3 and 32768 bytes", false},
			{"padded empty object", "    outputSchemaJSON: '   {}   '\n", "agents.zeta.outputSchemaJSON: must be a non-empty JSON object without a top-level Error key", false},
			{"json array", "    outputSchemaJSON: '[1,2]'\n", "agents.zeta.outputSchemaJSON: must be a non-empty JSON object without a top-level Error key", false},
			{"json number", "    outputSchemaJSON: '123'\n", "agents.zeta.outputSchemaJSON: must be a non-empty JSON object without a top-level Error key", false},
			{"json string", "    outputSchemaJSON: '\"abc\"'\n", "agents.zeta.outputSchemaJSON: must be a non-empty JSON object without a top-level Error key", false},
			{"json null literal", "    outputSchemaJSON: 'null'\n", "agents.zeta.outputSchemaJSON: must be a non-empty JSON object without a top-level Error key", false},
			{"malformed json", "    outputSchemaJSON: '{bad'\n", "agents.zeta.outputSchemaJSON: must be a non-empty JSON object without a top-level Error key", false},
			{"trailing json", "    outputSchemaJSON: '{\"type\":\"object\"} trailing'\n", "agents.zeta.outputSchemaJSON: must be a non-empty JSON object without a top-level Error key", false},
			{"top-level Error key", "    outputSchemaJSON: '{\"Error\":\"" + sentinel + "\"}'\n", "agents.zeta.outputSchemaJSON: must be a non-empty JSON object without a top-level Error key", true},
			{"malformed json with sentinel", "    outputSchemaJSON: '{\"secret\":\"" + sentinel + "'\n", "agents.zeta.outputSchemaJSON: must be a non-empty JSON object without a top-level Error key", true},
			{"oversized outputSchemaJSON", "    outputSchemaJSON: '" + oversized + "'\n", "agents.zeta.outputSchemaJSON: length must be between 3 and 32768 bytes", false},
			{"multibyte UTF-8 exceeding 32768 bytes within rune limit", "    outputSchemaJSON: '" + multibyteOverBytes + "'\n", "agents.zeta.outputSchemaJSON: length must be between 3 and 32768 bytes", false},
			{"numeric outputSchemaJSON", "    outputSchemaJSON: 123\n", "agents.zeta.outputSchemaJSON: must be a JSON string", false},
			{"boolean outputSchemaJSON", "    outputSchemaJSON: true\n", "agents.zeta.outputSchemaJSON: must be a JSON string", false},
			{"object outputSchemaJSON", "    outputSchemaJSON: {}\n", "agents.zeta.outputSchemaJSON: must be a JSON string", false},
			{"strict true without schema", "    outputSchemaStrict: true\n", "agents.zeta.outputSchemaStrict: requires outputSchemaJSON", false},
			{"strict false without schema", "    outputSchemaStrict: false\n", "agents.zeta.outputSchemaStrict: requires outputSchemaJSON", false},
			{"string outputSchemaStrict", "    outputSchemaJSON: '{\"type\":\"object\"}'\n    outputSchemaStrict: 'true'\n", "agents.zeta.outputSchemaStrict: must be a boolean", false},
			{"null outputSchemaStrict", "    outputSchemaJSON: '{\"type\":\"object\"}'\n    outputSchemaStrict: null\n", "agents.zeta.outputSchemaStrict: must be a boolean", false},
			{"numeric outputSchemaStrict", "    outputSchemaJSON: '{\"type\":\"object\"}'\n    outputSchemaStrict: 1\n", "agents.zeta.outputSchemaStrict: must be a boolean", false},
			{"unsafe positive int 2^53", "    outputSchemaJSON: '{\"type\":\"object\",\"description\":\"" + sentinel + "\",\"properties\":{\"n\":{\"type\":\"integer\",\"const\":9007199254740992}}}'\n", "agents.zeta.outputSchemaJSON: numeric values must stay within exact IEEE-754 safe integer bounds", true},
			{"unsafe positive int 2^53+1 in enum", "    outputSchemaJSON: '{\"type\":\"object\",\"description\":\"" + sentinel + "\",\"properties\":{\"n\":{\"type\":\"integer\",\"enum\":[0,9007199254740993]}}}'\n", "agents.zeta.outputSchemaJSON: numeric values must stay within exact IEEE-754 safe integer bounds", true},
			{"unsafe negative int -2^53 in defs", "    outputSchemaJSON: '{\"$defs\":{\"d\":{\"type\":\"integer\",\"const\":-9007199254740992}},\"type\":\"object\",\"description\":\"" + sentinel + "\",\"properties\":{\"n\":{\"$ref\":\"#/$defs/d\"}}}'\n", "agents.zeta.outputSchemaJSON: numeric values must stay within exact IEEE-754 safe integer bounds", true},
			{"unsafe negative int -(2^53+1)", "    outputSchemaJSON: '{\"type\":\"object\",\"description\":\"" + sentinel + "\",\"properties\":{\"n\":{\"type\":\"integer\",\"const\":-9007199254740993}}}'\n", "agents.zeta.outputSchemaJSON: numeric values must stay within exact IEEE-754 safe integer bounds", true},
			{"non-YAML-printable U+007F", "    outputSchemaJSON: '{\"type\":\"object\",\"description\":\"" + sentinel + "\\u007f\"}'\n", "agents.zeta.outputSchemaJSON: contains non-YAML-printable Unicode code points", true},
			{"non-YAML-printable U+0080", "    outputSchemaJSON: '{\"type\":\"object\",\"description\":\"" + sentinel + "\\u0080\"}'\n", "agents.zeta.outputSchemaJSON: contains non-YAML-printable Unicode code points", true},
			{"non-YAML-printable U+009F", "    outputSchemaJSON: '{\"type\":\"object\",\"description\":\"" + sentinel + "\\u009f\"}'\n", "agents.zeta.outputSchemaJSON: contains non-YAML-printable Unicode code points", true},
			{"non-YAML-printable U+FFFE", "    outputSchemaJSON: '{\"type\":\"object\",\"description\":\"" + sentinel + "\\ufffe\"}'\n", "agents.zeta.outputSchemaJSON: contains non-YAML-printable Unicode code points", true},
			{"non-YAML-printable U+FFFF", "    outputSchemaJSON: '{\"type\":\"object\",\"description\":\"" + sentinel + "\\uffff\"}'\n", "agents.zeta.outputSchemaJSON: contains non-YAML-printable Unicode code points", true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				path := valuesFile(t, agentYAML(tt.fields))

				withSchema := helmTemplate(t, "-f", path)
				assert.NotEqual(t, 0, withSchema.exit, "schema or template validation must reject")
				assert.Empty(t, withSchema.stdout, "nothing renders")
				if tt.checkLeak {
					assert.NotContains(t, withSchema.stdout+withSchema.stderr, sentinel, "rejected schema text must never be echoed")
				}

				skipSchema := helmTemplate(t, "--skip-schema-validation", "-f", path)
				assert.NotEqual(t, 0, skipSchema.exit, "drydock.validate must reject with --skip-schema-validation")
				assert.Empty(t, skipSchema.stdout, "nothing renders")
				assert.Contains(t, skipSchema.stderr, tt.wantSkipErr)
				if tt.checkLeak {
					assert.NotContains(t, skipSchema.stdout+skipSchema.stderr, sentinel, "drydock.validate must never echo schema text")
				}

				showOnly := helmTemplate(t, "--show-only", "templates/kagent/agents.yaml", "--skip-schema-validation", "-f", path)
				assert.NotEqual(t, 0, showOnly.exit, "standalone agents.yaml render must fail closed")
				assert.Empty(t, showOnly.stdout, "nothing renders")
				assert.Contains(t, showOnly.stderr, tt.wantSkipErr)
				if tt.checkLeak {
					assert.NotContains(t, showOnly.stdout+showOnly.stderr, sentinel, "standalone agents.yaml must never echo schema text")
				}
			})
		}
	})
}
