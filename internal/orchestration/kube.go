package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// agentsPath is the kagent Agent collection in the one namespace per-request Agents live in.
	agentsPath   = "/apis/api.kagent.dev/v1alpha3/namespaces/" + agentNamespace + "/agents"
	maxKubeReply = 256 << 10
	// listPageSize, listMaxPages and maxListReply bound one list: at most 1,000 Agents, 2 MiB a page. A list
	// past any bound is an error, never a partial answer.
	listPageSize = 100
	listMaxPages = 10
	maxListReply = 2 << 20
	// runHarness and buildHarness are the only Harnesses the admission policy admits for a per-request Agent:
	// buildHarness for a build agent, runHarness for every other.
	runHarness   = "kagent-default"
	buildHarness = "drydock-build"
	// buildEgressPolicy is the one EgressPolicy a build agent's Agent names. No other Agent names any.
	buildEgressPolicy = "drydock-build"
	// admissionPolicy is how the API server names the policy that bounds the filter's writes in a denial.
	admissionPolicy = "ValidatingAdmissionPolicy 'drydock-per-request-agents'"
	// canaryFinding is the policy's own text for the one forbidden addition the canary makes (a label).
	canaryFinding = "found: labels"
	// agentAPIVersion is the kagent API version the chart and the admission tests use.
	agentAPIVersion = "api.kagent.dev/v1alpha3"
)

// preReadyReasons are the reasons kagent v1.1.1 gives a Ready=False condition while an Agent has not built
// its golden snapshot: ActorTemplatePending (go/core/internal/controller/status.go:54), Blocked
// (status.go:72, a failure at an earlier stage), ActorTemplateRetrying (golden_retry.go:21, :170),
// ActorTemplateRejected (reconciler.go:435), ActorTemplateConflict (reconciler.go:450) and
// RuntimePreparationFailed (reconciler.go:494). A reason kagent adds later is not in the set, which fails
// closed.
var preReadyReasons = []string{
	"ActorTemplatePending", "Blocked", "ActorTemplateRetrying", "ActorTemplateRejected", "ActorTemplateConflict",
	"RuntimePreparationFailed",
}

// Errors of the per-request Agent client. Their text is fixed: the API server's own message, which can
// echo submitted values, never leaves this file.
var (
	errAgentNotFound = errors.New("per-request agent not found")
	errAgentExists   = errors.New("per-request agent already exists")
	errAgentQuota    = errors.New("per-request agent quota exceeded")
	errAgentRefused  = errors.New("per-request agent request refused")
	errAdmissionOpen = errors.New("per-request agent admission is not enforcing")
	errNotRunAgent   = errors.New("not a per-request agent name")
)

// AgentAPI reads, creates and deletes per-request kagent Agents with the filter's own ServiceAccount.
type AgentAPI struct {
	client     *http.Client
	origin     string
	credential func() (string, error)
}

// NewAgentAPI wraps client for the API server at origin (https://host[:port]). credential is called on
// every request, so a rotated ServiceAccount token is picked up.
func NewAgentAPI(client *http.Client, origin string, credential func() (string, error)) (*AgentAPI, error) {
	u, err := url.Parse(origin)
	if client == nil || credential == nil || err != nil || u.Scheme != "https" || u.Hostname() == "" ||
		u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.HasSuffix(u.Host, ":") {
		return nil, errBackend
	}
	return &AgentAPI{client: directClient(client), origin: origin, credential: credential}, nil
}

// repoSpec is one repository of a per-request Agent's workspace.
type repoSpec struct {
	URL           string         `json:"url"`
	Ref           string         `json:"ref"`
	CredentialRef *credentialRef `json:"credentialRef,omitempty"`
}

// credentialRef names the Secret, and its key, that holds a private repository's credential.
type credentialRef struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// thinRepository is the repository of a thin Agent. secret is "" for a public repository.
func thinRepository(repoURL, commit, secret string) repoSpec {
	repo := repoSpec{URL: repoURL, Ref: commit}
	if secret != "" {
		repo.CredentialRef = &credentialRef{Name: secret, Key: credentialKey}
	}
	return repo
}

// agentSpec is the only spec shape the admission policy admits.
type agentSpec struct {
	Template struct {
		Ref struct {
			Name string `json:"name"`
		} `json:"ref"`
	} `json:"template"`
	HarnessRef struct {
		Name string `json:"name"`
	} `json:"harnessRef"`
	Workspace *struct {
		Repositories []repoSpec `json:"repositories"`
	} `json:"workspace,omitempty"`
	EgressPolicyRefs []egressPolicyRef `json:"egressPolicyRefs,omitempty"`
}

// egressPolicyRef names an EgressPolicy. A reference with any other key is not thin.
type egressPolicyRef struct {
	Name string `json:"name"`
}

// harnessName is the Harness of a per-request Agent.
func harnessName(build bool) string {
	if build {
		return buildHarness
	}
	return runHarness
}

// egressRefs is the egressPolicyRefs of a thin Agent on harness: the one entry on buildHarness, and no key on
// any other.
func egressRefs(harness string) []egressPolicyRef {
	if harness != buildHarness {
		return nil
	}
	return []egressPolicyRef{{Name: buildEgressPolicy}}
}

func thinSpec(definition, repoURL, commit, secret string, build bool) agentSpec {
	var s agentSpec
	s.Template.Ref.Name = definition
	s.HarnessRef.Name = harnessName(build)
	s.EgressPolicyRefs = egressRefs(s.HarnessRef.Name)
	s.Workspace = &struct {
		Repositories []repoSpec `json:"repositories"`
	}{Repositories: []repoSpec{thinRepository(repoURL, commit, secret)}}
	return s
}

// agentState is what the filter reads of an Agent.
type agentState struct {
	Name    string
	UID     string
	Created time.Time
	Ready   bool
	// NeverReady is true only on positive evidence that the Agent has not been Ready yet, and it is the one
	// state a Ready deadline may act on: an Agent that was ever Ready may hold sessions that a delete would
	// orphan. The evidence is status.latestSuccessfulRevision empty (kagent v1.1.1 sets it in the same write
	// as Ready=True, go/core/internal/controller/status.go:57-58, and carries it into every later write,
	// status.go:20 and :28) and either no status conditions at all (before kagent's first status write) or a
	// Ready condition of status False with a reason in preReadyReasons. Any other shape (Ready Unknown, an
	// unrecognised reason, conditions without Ready) is possibly once Ready and so fails closed: the
	// not-Ready rules leave it alone and only the age and pressure rules can remove it.
	NeverReady bool
	// Deleting is true while metadata.deletionTimestamp is set: the Agent is on its way out and is neither
	// reused nor sent to.
	Deleting bool
	// Thin is true when the spec decoded with no key the policy does not admit and its egressPolicyRefs are
	// exactly those of its Harness.
	Thin bool
	// Credential is true when the spec holds a credentialRef, thin or not. The admission policy admits no other
	// credential field.
	Credential bool
	Spec       agentSpec
}

// matches is true only for exactly the Agent the filter would create for these inputs.
func (s agentState) matches(definition, repoURL, commit, secret string, build bool) bool {
	return s.Thin && reflect.DeepEqual(s.Spec, thinSpec(definition, repoURL, commit, secret, build))
}

// get reads one per-request Agent. It returns errAgentNotFound when the Agent does not exist.
func (a *AgentAPI) get(ctx context.Context, name string) (agentState, error) {
	if !isRunAgentName(name) {
		return agentState{}, errNotRunAgent
	}
	status, data, err := a.do(ctx, http.MethodGet, agentsPath+"/"+name, "", nil, maxKubeReply)
	if err != nil {
		return agentState{}, err
	}
	if err := statusError(status, data); err != nil {
		return agentState{}, err
	}
	return decodeAgent(name, data)
}

// list reads every per-request Agent. It follows the continue token for at most listMaxPages pages and
// returns only items whose name is a run name (a release Agent is dropped here, before any rule sees it).
// Any failure, an item that does not decode or a list that does not end in time returns an error and no
// items, so a caller that counts never counts a partial list.
func (a *AgentAPI) list(ctx context.Context) ([]agentState, error) {
	var agents []agentState
	token := ""
	for range listMaxPages {
		query := "?limit=" + strconv.Itoa(listPageSize)
		if token != "" {
			query += "&continue=" + url.QueryEscape(token)
		}
		status, data, err := a.do(ctx, http.MethodGet, agentsPath, query, nil, maxListReply)
		if err != nil {
			return nil, err
		}
		if err := statusError(status, data); err != nil {
			return nil, err
		}
		var page struct {
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return nil, &callError{errBackend, classDecode, status}
		}
		for _, item := range page.Items {
			var meta struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal(item, &meta); err != nil {
				return nil, &callError{errBackend, classDecode, status}
			}
			if !isRunAgentName(meta.Metadata.Name) {
				continue
			}
			state, err := decodeAgent(meta.Metadata.Name, item)
			if err != nil {
				return nil, err
			}
			agents = append(agents, state)
		}
		if token = page.Metadata.Continue; token == "" {
			return agents, nil
		}
	}
	return nil, &callError{errBackend, classTooLarge, 0}
}

func decodeAgent(name string, data []byte) (agentState, error) {
	var obj struct {
		Metadata struct {
			Name              string  `json:"name"`
			UID               string  `json:"uid"`
			CreationTimestamp string  `json:"creationTimestamp"`
			DeletionTimestamp *string `json:"deletionTimestamp"`
		} `json:"metadata"`
		Spec   json.RawMessage `json:"spec"`
		Status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
				Reason string `json:"reason"`
			} `json:"conditions"`
			LatestSuccessfulRevision string `json:"latestSuccessfulRevision"`
		} `json:"status"`
	}
	if err := json.Unmarshal(data, &obj); err != nil || obj.Metadata.Name != name || obj.Metadata.UID == "" {
		return agentState{}, &callError{errBackend, classDecode, 0}
	}
	created, err := time.Parse(time.RFC3339, obj.Metadata.CreationTimestamp)
	if err != nil {
		return agentState{}, &callError{errBackend, classDecode, 0}
	}
	state := agentState{Name: name, UID: obj.Metadata.UID, Created: created, Deleting: obj.Metadata.DeletionTimestamp != nil}
	// pending is true while no Ready condition has a reason other than a known pre-Ready one.
	pending := len(obj.Status.Conditions) == 0
	for _, c := range obj.Status.Conditions {
		if c.Type == "Ready" {
			state.Ready = c.Status == "True"
			pending = c.Status == "False" && slices.Contains(preReadyReasons, c.Reason)
		}
	}
	state.NeverReady = !state.Ready && pending && obj.Status.LatestSuccessfulRevision == ""
	state.Credential = bytes.Contains(obj.Spec, []byte(`"credentialRef"`))
	dec := json.NewDecoder(bytes.NewReader(obj.Spec))
	dec.DisallowUnknownFields()
	state.Thin = dec.Decode(&state.Spec) == nil &&
		reflect.DeepEqual(state.Spec.EgressPolicyRefs, egressRefs(state.Spec.HarnessRef.Name))
	if !state.Thin {
		state.Spec = agentSpec{}
	}
	return state, nil
}

// create posts the thin Agent. errAgentExists means the name is taken, whoever took it.
func (a *AgentAPI) create(ctx context.Context, name, definition, repoURL, commit, secret string, build bool) error {
	body, err := agentManifest(name, definition, repoURL, commit, secret, build, nil)
	if err != nil {
		return err
	}
	status, data, err := a.do(ctx, http.MethodPost, agentsPath, "", body, maxKubeReply)
	if err != nil {
		return err
	}
	return statusError(status, data)
}

// admissionEnforcing asks the API server, with a server-side dry run, to admit the Agent the filter is
// about to create plus one forbidden label. It returns nil only when the per-request policy denies that
// request (HTTP 422, the policy's own text), so a policy that is absent, not yet in effect or bound to
// Audit makes no create. Nothing is persisted.
func (a *AgentAPI) admissionEnforcing(ctx context.Context, name, definition, repoURL, commit, secret string, build bool) error {
	body, err := agentManifest(name, definition, repoURL, commit, secret, build, map[string]string{"drydock-admission-canary": "true"})
	if err != nil {
		return err
	}
	status, data, err := a.do(ctx, http.MethodPost, agentsPath, "?dryRun=All", body, maxKubeReply)
	if err != nil {
		return err
	}
	if status == http.StatusUnprocessableEntity {
		message := statusMessage(data)
		if strings.Contains(message, admissionPolicy) && strings.Contains(message, canaryFinding) {
			return nil
		}
		return &callError{errAdmissionOpen, classAdmissionOpen, status}
	}
	switch err := statusError(status, data); {
	case err == nil, errors.Is(err, errAgentExists), errors.Is(err, errAgentNotFound):
		return &callError{errAdmissionOpen, classAdmissionOpen, status}
	default:
		return err
	}
}

// remove deletes one Agent, only if it still has uid. A missing Agent, or one replaced since, is success.
func (a *AgentAPI) remove(ctx context.Context, name, uid string) error {
	if !isRunAgentName(name) {
		return errNotRunAgent
	}
	if uid == "" {
		return errAgentRefused
	}
	options := map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": map[string]string{"uid": uid}}
	body, err := json.Marshal(options)
	if err != nil {
		return errBackend
	}
	status, data, err := a.do(ctx, http.MethodDelete, agentsPath+"/"+name, "", body, maxKubeReply)
	if err != nil {
		return err
	}
	switch err := statusError(status, data); {
	case err == nil, errors.Is(err, errAgentNotFound), errors.Is(err, errAgentExists):
		return nil
	default:
		return err
	}
}

func agentManifest(name, definition, repoURL, commit, secret string, build bool, labels map[string]string) ([]byte, error) {
	if !isRunAgentName(name) {
		return nil, errNotRunAgent
	}
	meta := map[string]any{"name": name, "namespace": agentNamespace}
	if labels != nil {
		meta["labels"] = labels
	}
	body, err := json.Marshal(map[string]any{
		"apiVersion": agentAPIVersion, "kind": "Agent", "metadata": meta, "spec": thinSpec(definition, repoURL, commit, secret, build),
	})
	if err != nil {
		return nil, errBackend
	}
	return body, nil
}

// sendError is errBackend for a request that got no whole reply, joined with the context error when the
// context ended.
func sendError(ctx context.Context, err error, status int) error {
	fixed := errBackend
	if ctx.Err() != nil {
		fixed = fmt.Errorf("%w: %w", errBackend, ctx.Err())
	}
	return &callError{fixed, transportClass(err), status}
}

// do sends one request with the filter's credential. A transport failure is errBackend, joined with the
// context error when the context ended, so a caller can tell a cancelled wait from a refusal. A reply
// over limit bytes is an error.
func (a *AgentAPI) do(ctx context.Context, method, path, query string, body []byte, limit int64) (int, []byte, error) {
	token, err := a.credential()
	if err != nil || token == "" {
		return 0, nil, &callError{errBackend, classCredential, 0}
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.origin+path+query, reader)
	if err != nil {
		return 0, nil, errBackend
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		// The error text carries the URL and is dropped; only the context's own error is kept.
		return 0, nil, sendError(ctx, err, 0)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := readBounded(resp.Body, limit)
	if err != nil {
		return 0, nil, sendError(ctx, err, resp.StatusCode)
	}
	return resp.StatusCode, data, nil
}

// statusError maps an HTTP status to one of the fixed errors. A policy denial, a missing RBAC grant and
// a malformed request are all refused: the caller is told only that the write was not permitted.
func statusError(status int, data []byte) error {
	var err error
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusNotFound:
		err = errAgentNotFound
	case status == http.StatusConflict:
		err = errAgentExists
	case status == http.StatusForbidden && strings.Contains(statusMessage(data), "exceeded quota"):
		err = errAgentQuota
	case status == http.StatusBadRequest, status == http.StatusUnauthorized, status == http.StatusForbidden,
		status == http.StatusUnprocessableEntity:
		err = errAgentRefused
	default:
		err = errBackend
	}
	return &callError{err, classStatus, status}
}

// statusMessage is the message of a Kubernetes Status body, or empty. It is for matching only.
func statusMessage(data []byte) string {
	var s struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &s) != nil {
		return ""
	}
	return s.Message
}
