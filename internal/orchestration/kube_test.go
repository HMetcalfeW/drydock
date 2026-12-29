package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testRepoURL    = "https://github.com/octocat/Hello-World"
	testRepoCommit = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
	testKubeToken  = "fixture-sa-token-0001"
	testRunName    = "dd-run-9dc0663f717cd8d78621"
)

const quotaMessage = `agents.api.kagent.dev "dd-run-9dc0663f717cd8d78621" is forbidden: exceeded quota: drydock-agents, requested: count/agents.api.kagent.dev=1, used: count/agents.api.kagent.dev=20, limited: count/agents.api.kagent.dev=20`

// statusBody is a Kubernetes Status as the API server writes it.
func statusBody(code int, reason, message string) string {
	data, _ := json.Marshal(map[string]any{
		"kind": "Status", "apiVersion": "v1", "status": "Failure", "message": message, "reason": reason, "code": code,
	})
	return string(data)
}

// policyDenial is the body of the API server's answer to a request the per-request policy denies.
func policyDenial(finding string) string {
	return statusBody(http.StatusUnprocessableEntity, "Invalid",
		`Agent.api.kagent.dev "`+testRunName+`" is invalid: : `+admissionPolicy+` with binding 'drydock-per-request-agents' denied request: metadata may carry only name and namespace; `+finding)
}

// agentObject renders an Agent as the API server returns it, its Ready status last changed when it was created.
func agentObject(name, uid string, created time.Time, ready *bool, spec any) string {
	return agentObjectWith(name, uid, created, time.Time{}, false, ready != nil && *ready, ready, spec)
}

// agentObjectWith also sets when the Ready condition last changed (zero: at creation), whether the Agent
// is being deleted and whether it was ever Ready, which kagent records as status.latestSuccessfulRevision.
func agentObjectWith(name, uid string, created, changed time.Time, deleting, everReady bool, ready *bool, spec any) string {
	if changed.IsZero() {
		changed = created
	}
	meta := map[string]any{"name": name, "namespace": agentNamespace, "uid": uid, "creationTimestamp": created.UTC().Format(time.RFC3339)}
	if deleting {
		meta["deletionTimestamp"] = changed.UTC().Format(time.RFC3339)
	}
	obj := map[string]any{"apiVersion": agentAPIVersion, "kind": "Agent", "metadata": meta, "spec": spec}
	if ready != nil {
		status, readyReason := "False", "ActorTemplatePending"
		if *ready {
			status, readyReason = "True", "Ready"
		}
		obj["status"] = map[string]any{"conditions": []any{
			map[string]any{"type": "Accepted", "status": "True"},
			map[string]any{"type": "Ready", "status": status, "reason": readyReason, "lastTransitionTime": changed.UTC().Format(time.RFC3339)},
		}}
	}
	if everReady {
		status, _ := obj["status"].(map[string]any)
		if status == nil {
			status = map[string]any{}
			obj["status"] = status
		}
		status["latestSuccessfulRevision"] = "rev-1"
	}
	data, _ := json.Marshal(obj)
	return string(data)
}

func ptr[T any](v T) *T { return &v }

// seen is one request a fake server received.
type seen struct {
	Method, Path, Query, Authorization, ContentType, Accept string
	Body                                                    string
}

type recorder struct {
	mu   sync.Mutex
	reqs []seen
}

func (r *recorder) add(req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	req.Body = io.NopCloser(bytes.NewReader(body)) // the handler reads it again
	s := seen{
		Method: req.Method, Path: req.URL.Path, Query: req.URL.RawQuery,
		Authorization: req.Header.Get("Authorization"), ContentType: req.Header.Get("Content-Type"),
		Accept: req.Header.Get("Accept"), Body: string(body),
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, s)
}

func (r *recorder) all() []seen {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]seen(nil), r.reqs...)
}

func (r *recorder) count() int { return len(r.all()) }

// newKubeServer serves handler over TLS and returns an AgentAPI that reads testKubeToken.
func newKubeServer(t *testing.T, handler http.HandlerFunc) (*AgentAPI, *recorder) {
	t.Helper()
	rec := &recorder{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	api, err := NewAgentAPI(srv.Client(), srv.URL, func() (string, error) { return testKubeToken, nil })
	require.NoError(t, err)
	return api, rec
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func TestAgentAPIConstructor(t *testing.T) {
	t.Parallel()
	credential := func() (string, error) { return "x", nil }
	for _, tc := range []struct {
		name       string
		client     *http.Client
		origin     string
		credential func() (string, error)
		ok         bool
	}{
		{"https origin", http.DefaultClient, "https://kubernetes.default.svc", credential, true},
		{"https origin with a port", http.DefaultClient, "https://10.0.0.1:443", credential, true},
		{"http origin", http.DefaultClient, "http://kubernetes.default.svc", credential, false},
		{"a path", http.DefaultClient, "https://kubernetes.default.svc/api", credential, false},
		{"a trailing slash", http.DefaultClient, "https://kubernetes.default.svc/", credential, false},
		{"user info", http.DefaultClient, "https://u:p@kubernetes.default.svc", credential, false},
		{"a query", http.DefaultClient, "https://kubernetes.default.svc?x=1", credential, false},
		{"an empty query mark", http.DefaultClient, "https://kubernetes.default.svc?", credential, false},
		{"a fragment", http.DefaultClient, "https://kubernetes.default.svc#x", credential, false},
		{"no host", http.DefaultClient, "https://", credential, false},
		{"an empty port", http.DefaultClient, "https://kubernetes.default.svc:", credential, false},
		{"no client", nil, "https://kubernetes.default.svc", credential, false},
		{"no credential", http.DefaultClient, "https://kubernetes.default.svc", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api, err := NewAgentAPI(tc.client, tc.origin, tc.credential)
			if tc.ok {
				require.NoError(t, err)
				assert.NotNil(t, api)
				return
			}
			require.ErrorIs(t, err, errBackend)
			assert.Nil(t, api)
		})
	}
}

func TestAgentAPIRequests(t *testing.T) {
	t.Parallel()
	const collection = "/apis/api.kagent.dev/v1alpha3/namespaces/kagent/agents"
	thin := thinSpec("sample", testRepoURL, testRepoCommit, "", false)
	created := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		status int
		body   string
		call   func(*AgentAPI) error
		want   seen
	}{
		{"get", 200, agentObject(testRunName, "uid-1", created, ptr(true), thin), func(a *AgentAPI) error {
			_, err := a.get(t.Context(), testRunName)
			return err
		}, seen{Method: http.MethodGet, Path: collection + "/" + testRunName, Accept: "application/json"}},
		{"create", 201, `{}`, func(a *AgentAPI) error {
			return a.create(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit, "", false)
		}, seen{Method: http.MethodPost, Path: collection, ContentType: "application/json", Accept: "application/json"}},
		{"canary", 422, policyDenial("found: labels"), func(a *AgentAPI) error {
			return a.admissionEnforcing(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit, "", false)
		}, seen{Method: http.MethodPost, Path: collection, Query: "dryRun=All", ContentType: "application/json", Accept: "application/json"}},
		{"remove", 200, `{}`, func(a *AgentAPI) error {
			return a.remove(t.Context(), testRunName, "uid-1")
		}, seen{Method: http.MethodDelete, Path: collection + "/" + testRunName, ContentType: "application/json", Accept: "application/json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api, rec := newKubeServer(t, reply(tc.status, tc.body))
			require.NoError(t, tc.call(api))
			got := rec.all()
			require.Len(t, got, 1)
			want := tc.want
			want.Authorization = "Bearer " + testKubeToken
			got[0].Body = ""
			assert.Equal(t, want, got[0])
		})
	}
}

func TestAgentAPIBodies(t *testing.T) {
	t.Parallel()
	api, rec := newKubeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.RawQuery == "dryRun=All" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, policyDenial("found: labels"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{}`)
	})
	require.NoError(t, api.create(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit, "", false))
	require.NoError(t, api.admissionEnforcing(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit, "", false))
	require.NoError(t, api.remove(t.Context(), testRunName, "uid-1"))
	reqs := rec.all()
	require.Len(t, reqs, 3)

	spec := `"spec":{"template":{"ref":{"name":"sample"}},"harnessRef":{"name":"kagent-default"},"workspace":{"repositories":[{"url":"` + testRepoURL + `","ref":"` + testRepoCommit + `"}]}}`
	assert.JSONEq(t, `{"apiVersion":"api.kagent.dev/v1alpha3","kind":"Agent","metadata":{"name":"`+testRunName+`","namespace":"kagent"},`+spec+`}`, reqs[0].Body,
		"the real create is the thin Agent and nothing else")
	assert.JSONEq(t, `{"apiVersion":"api.kagent.dev/v1alpha3","kind":"Agent","metadata":{"name":"`+testRunName+`","namespace":"kagent","labels":{"drydock-admission-canary":"true"}},`+spec+`}`, reqs[1].Body,
		"the canary is the same Agent plus one label")
	assert.Empty(t, reqs[0].Query, "only the canary is a dry run")
	assert.JSONEq(t, `{"apiVersion":"v1","kind":"DeleteOptions","preconditions":{"uid":"uid-1"}}`, reqs[2].Body)
}

func TestAgentAPIBearerReadEveryCall(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	rec := &recorder{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	api, err := NewAgentAPI(srv.Client(), srv.URL, func() (string, error) {
		return "rotated-token-" + strconv.Itoa(int(calls.Add(1))), nil
	})
	require.NoError(t, err)
	for range 3 {
		_, err := api.get(t.Context(), testRunName)
		require.ErrorIs(t, err, errAgentNotFound)
	}
	var got []string
	for _, r := range rec.all() {
		got = append(got, r.Authorization)
	}
	assert.Equal(t, []string{"Bearer rotated-token-1", "Bearer rotated-token-2", "Bearer rotated-token-3"}, got)
}

func TestAgentAPICredentialFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		token string
		err   error
	}{
		{"the credential cannot be read", "", errors.New("open /var/run/secrets/token: secret-path-detail")},
		{"the credential is empty", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := &recorder{}
			srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { rec.add(r) }))
			t.Cleanup(srv.Close)
			api, err := NewAgentAPI(srv.Client(), srv.URL, func() (string, error) { return tc.token, tc.err })
			require.NoError(t, err)
			_, err = api.get(t.Context(), testRunName)
			require.ErrorIs(t, err, errBackend)
			assert.NotContains(t, err.Error(), "secret-path-detail")
			assert.Zero(t, rec.count(), "no request goes out without a credential")
		})
	}
}

func TestAgentAPIStatusMapping(t *testing.T) {
	t.Parallel()
	forbidden := statusBody(403, "Forbidden", `agents.api.kagent.dev "x" is forbidden: User "system:serviceaccount:kagent:orchestration-filter" cannot create resource`)
	for _, tc := range []struct {
		name   string
		status int
		body   string
		get    error
		create error
		remove error
	}{
		{"200 or 201", 200, `{}`, errBackend, nil, nil},
		{"404", 404, statusBody(404, "NotFound", "not found"), errAgentNotFound, errAgentNotFound, nil},
		{"409", 409, statusBody(409, "AlreadyExists", "already exists"), errAgentExists, errAgentExists, nil},
		{"403 quota", 403, statusBody(403, "Forbidden", quotaMessage), errAgentQuota, errAgentQuota, errAgentQuota},
		{"403 RBAC", 403, forbidden, errAgentRefused, errAgentRefused, errAgentRefused},
		{"401", 401, statusBody(401, "Unauthorized", "Unauthorized"), errAgentRefused, errAgentRefused, errAgentRefused},
		{"400", 400, statusBody(400, "BadRequest", "bad"), errAgentRefused, errAgentRefused, errAgentRefused},
		{"422 policy denial", 422, policyDenial("found: labels"), errAgentRefused, errAgentRefused, errAgentRefused},
		{"429", 429, statusBody(429, "TooManyRequests", "slow down"), errBackend, errBackend, errBackend},
		{"500", 500, statusBody(500, "InternalError", "etcd: leader lost"), errBackend, errBackend, errBackend},
		{"503", 503, "upstream connect error", errBackend, errBackend, errBackend},
		{"403 with a body that is not a Status", 403, "<html>forbidden</html>", errAgentRefused, errAgentRefused, errAgentRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api, _ := newKubeServer(t, reply(tc.status, tc.body))
			_, err := api.get(t.Context(), testRunName)
			require.ErrorIs(t, err, tc.get, "get")
			err = api.create(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit, "", false)
			if tc.create == nil {
				require.NoError(t, err, "create")
			} else {
				require.ErrorIs(t, err, tc.create, "create")
			}
			err = api.remove(t.Context(), testRunName, "uid-1")
			if tc.remove == nil {
				assert.NoError(t, err, "remove")
			} else {
				assert.ErrorIs(t, err, tc.remove, "remove")
			}
		})
	}
}

func TestAgentAPIServerTextNeverLeaves(t *testing.T) {
	t.Parallel()
	const secretText = "leaked-server-text-with-" + testKubeToken
	for _, status := range []int{400, 401, 403, 404, 409, 422, 429, 500, 502} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			api, _ := newKubeServer(t, reply(status, statusBody(status, "X", secretText)))
			_, getErr := api.get(t.Context(), testRunName)
			createErr := api.create(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit, "", false)
			canaryErr := api.admissionEnforcing(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit, "", false)
			removeErr := api.remove(t.Context(), testRunName, "uid-1")
			for _, err := range []error{getErr, createErr, canaryErr, removeErr} {
				if err == nil {
					continue
				}
				assert.NotContains(t, err.Error(), secretText)
				assert.NotContains(t, err.Error(), testKubeToken)
				assert.NotContains(t, err.Error(), "127.0.0.1", "no URL in an error")
			}
		})
	}
}

func TestAgentAPITransportErrorsCarryNothing(t *testing.T) {
	t.Parallel()
	// A closed server: the dial error text names the address.
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	closed, err := NewAgentAPI(srv.Client(), srv.URL, func() (string, error) { return testKubeToken, nil })
	require.NoError(t, err)
	srv.Close()
	_, err = closed.get(t.Context(), testRunName)
	require.ErrorIs(t, err, errBackend)
	assert.Equal(t, errBackend.Error(), err.Error())
}

func TestAgentAPIOversizedReply(t *testing.T) {
	t.Parallel()
	created := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	agent := agentObject(testRunName, "u", created, ptr(true), thinSpec("sample", testRepoURL, testRepoCommit, "", false))
	for _, tc := range []struct {
		name string
		size int
		ok   bool
	}{
		{"a reply at the limit is read", maxKubeReply, true},
		{"a reply one byte over is refused", maxKubeReply + 1, false},
		{"a reply far over is refused", 4 * maxKubeReply, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api, _ := newKubeServer(t, reply(200, agent+strings.Repeat(" ", tc.size-len(agent))))
			_, err := api.get(t.Context(), testRunName)
			if tc.ok {
				assert.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errBackend)
			assert.Equal(t, errBackend.Error(), err.Error())
		})
	}
}

func TestAgentAPIRefusesNamesOutsideRunPattern(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"", "sample", "triage", "subscription-probe", "dd-run-", "dd-run-0123456789abcdef012", // 19 hex
		"dd-run-0123456789abcdef01234", "dd-run-0123456789ABCDEF0123", "dd-run-0123456789abcdef0123/", // 21 hex, upper, slash
		"dd-run-0123456789abcdef0123\n", "../agents/sample", "dd-run-0123456789abcdef0123?x=1", " dd-run-0123456789abcdef0123",
		"xdd-run-0123456789abcdef0123", "dd-run-0123456789abcdef0123.json",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, rec := newKubeServer(t, reply(200, `{}`))
			_, err := api.get(t.Context(), name)
			require.ErrorIs(t, err, errNotRunAgent, "get")
			require.ErrorIs(t, api.create(t.Context(), name, "sample", testRepoURL, testRepoCommit, "", false), errNotRunAgent, "create")
			require.ErrorIs(t, api.admissionEnforcing(t.Context(), name, "sample", testRepoURL, testRepoCommit, "", false), errNotRunAgent, "canary")
			require.ErrorIs(t, api.remove(t.Context(), name, "uid-1"), errNotRunAgent, "remove")
			assert.Zero(t, rec.count(), "no request is built for a name outside the run pattern")
		})
	}
}

func TestAgentAPICanary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"the policy denies the label", 422, policyDenial("found: labels"), nil},
		{"the other policy denies", 422, strings.ReplaceAll(policyDenial("found: labels"), "drydock-per-request-agents", "drydock-per-request-names-reserved"), errAdmissionOpen},
		{"the policy denies something else", 422, policyDenial("found: finalizers"), errAdmissionOpen},
		{"an invalid object with no policy", 422, statusBody(422, "Invalid", "spec.template: Required value"), errAdmissionOpen},
		{"the dry run is admitted (201)", 201, `{}`, errAdmissionOpen},
		{"the dry run is admitted (200)", 200, `{}`, errAdmissionOpen},
		{"the name exists, so admission passed", 409, statusBody(409, "AlreadyExists", "exists"), errAdmissionOpen},
		{"the policy denial arrives as 403", 403, strings.ReplaceAll(policyDenial("found: labels"), `"code":422`, `"code":403`), errAgentRefused},
		{"RBAC refuses", 403, statusBody(403, "Forbidden", "cannot create resource"), errAgentRefused},
		{"the quota is full", 403, statusBody(403, "Forbidden", quotaMessage), errAgentQuota},
		{"the API server fails", 500, statusBody(500, "InternalError", "boom"), errBackend},
		{"the API server is overloaded", 429, "", errBackend},
		{"not found", 404, statusBody(404, "NotFound", "no"), errAdmissionOpen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api, _ := newKubeServer(t, reply(tc.status, tc.body))
			err := api.admissionEnforcing(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit, "", false)
			if tc.want == nil {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, tc.want)
		})
	}
}

func TestAgentAPIGetDecoding(t *testing.T) {
	t.Parallel()
	created := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	thin := thinSpec("sample", testRepoURL, testRepoCommit, "", false)
	withKey := func(key string, value any) map[string]any {
		raw, _ := json.Marshal(thin)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		m[key] = value
		return m
	}
	for _, tc := range []struct {
		name  string
		body  string
		err   error
		ready bool
		thin  bool
	}{
		{"ready", agentObject(testRunName, "u", created, ptr(true), thin), nil, true, true},
		{"not ready", agentObject(testRunName, "u", created, ptr(false), thin), nil, false, true},
		{"no status yet", agentObject(testRunName, "u", created, nil, thin), nil, false, true},
		{"a spec key the policy does not admit", agentObject(testRunName, "u", created, ptr(true), withKey("egressPolicyRefs", []any{})), nil, true, false},
		{"an inline template", agentObject(testRunName, "u", created, ptr(true), withKey("template", map[string]any{"inline": map[string]any{}})), nil, true, false},
		{"a key the policy does not admit on the credential", agentObject(testRunName, "u", created, ptr(true), map[string]any{
			"template": map[string]any{"ref": map[string]any{"name": "sample"}}, "harnessRef": map[string]any{"name": "kagent-default"},
			"workspace": map[string]any{"repositories": []any{map[string]any{"url": testRepoURL, "ref": testRepoCommit, "credentialRef": map[string]any{"name": "x", "key": "authorization", "optional": false}}}},
		}), nil, true, false},
		{"another name in the reply", agentObject("dd-run-00000000000000000000", "u", created, ptr(true), thin), errBackend, false, false},
		{"no uid", agentObject(testRunName, "", created, ptr(true), thin), errBackend, false, false},
		{"a bad creation time", strings.Replace(agentObject(testRunName, "u", created, ptr(true), thin), "2026-12-20T10:00:00Z", "yesterday", 1), errBackend, false, false},
		{"not JSON", `<html>`, errBackend, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api, _ := newKubeServer(t, reply(200, tc.body))
			got, err := api.get(t.Context(), testRunName)
			if tc.err != nil {
				assert.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.ready, got.Ready)
			assert.Equal(t, tc.thin, got.Thin)
			assert.Equal(t, "u", got.UID)
			assert.True(t, got.Created.Equal(created))
			assert.Equal(t, tc.thin, got.matches("sample", testRepoURL, testRepoCommit, "", false), "only a spec with no unknown key is reused")
		})
	}
}

func TestAgentAPIStateMatches(t *testing.T) {
	t.Parallel()
	good := func() agentState {
		return agentState{Thin: true, Spec: thinSpec("sample", testRepoURL, testRepoCommit, "", false)}
	}
	for _, tc := range []struct {
		name   string
		change func(*agentState)
		want   bool
	}{
		{"exact", func(*agentState) {}, true},
		{"not thin", func(s *agentState) { s.Thin = false }, false},
		{"another definition", func(s *agentState) { s.Spec.Template.Ref.Name = "triage" }, false},
		{"another harness", func(s *agentState) { s.Spec.HarnessRef.Name = "claude-default" }, false},
		{"another URL", func(s *agentState) { s.Spec.Workspace.Repositories[0].URL = "https://github.com/octocat/other" }, false},
		{"another commit", func(s *agentState) { s.Spec.Workspace.Repositories[0].Ref = strings.Repeat("a", 40) }, false},
		{"no workspace", func(s *agentState) { s.Spec.Workspace = nil }, false},
		{"no repository", func(s *agentState) { s.Spec.Workspace.Repositories = nil }, false},
		{"two repositories", func(s *agentState) {
			s.Spec.Workspace.Repositories = append(s.Spec.Workspace.Repositories, s.Spec.Workspace.Repositories[0])
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := good()
			tc.change(&s)
			assert.Equal(t, tc.want, s.matches("sample", testRepoURL, testRepoCommit, "", false))
		})
	}
}

// A listed repository's Agent is reused only with exactly its own Secret, and an unlisted one only with none.
func TestAgentAPIStateMatchesCredential(t *testing.T) {
	t.Parallel()
	const own = "github-read-example"
	ref := func(name, key string) *credentialRef { return &credentialRef{Name: name, Key: key} }
	for _, tc := range []struct {
		name   string
		has    *credentialRef
		secret string
		want   bool
	}{
		{"listed, exact", ref(own, "authorization"), own, true},
		{"listed, missing", nil, own, false},
		{"listed, another name", ref("github-read-other", "authorization"), own, false},
		{"listed, another key", ref(own, "token"), own, false},
		{"listed, no key", ref(own, ""), own, false},
		{"unlisted, none", nil, "", true},
		{"unlisted, a credential", ref(own, "authorization"), "", false},
		{"unlisted, an empty credential", ref("", ""), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := agentState{Thin: true, Spec: thinSpec("sample", testRepoURL, testRepoCommit, "", false)}
			s.Spec.Workspace.Repositories[0].CredentialRef = tc.has
			assert.Equal(t, tc.want, s.matches("sample", testRepoURL, testRepoCommit, tc.secret, false))
		})
	}
}

// The Agent of a listed repository and its admission canary name the Secret, and what the API server returns of
// it is read back as the same Agent. An extra key on the credential is not.
func TestAgentAPICredentialRef(t *testing.T) {
	t.Parallel()
	const own = "github-read-example"
	api, rec := newKubeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "dryRun=All" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, policyDenial("found: labels"))
			return
		}
		_, _ = io.WriteString(w, `{}`)
	})
	require.NoError(t, api.create(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit, own, false))
	require.NoError(t, api.admissionEnforcing(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit, own, false))
	reqs := rec.all()
	require.Len(t, reqs, 2)
	want := `[{"url":"` + testRepoURL + `","ref":"` + testRepoCommit + `","credentialRef":{"name":"` + own + `","key":"authorization"}}]`
	for _, req := range reqs {
		var body struct {
			Spec struct {
				Workspace struct {
					Repositories json.RawMessage `json:"repositories"`
				} `json:"workspace"`
			} `json:"spec"`
		}
		require.NoError(t, json.Unmarshal([]byte(req.Body), &body))
		assert.JSONEq(t, want, string(body.Spec.Workspace.Repositories))
	}

	for _, tc := range []struct {
		name  string
		extra string
		want  bool
	}{
		{"as written", "", true},
		{"optional", `,"optional":false`, false},
		{"a credential provider", `,"credentialProvider":"x"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var spec map[string]any
			require.NoError(t, json.Unmarshal([]byte(`{"template":{"ref":{"name":"sample"}},"harnessRef":{"name":"kagent-default"},"workspace":{"repositories":[{"url":"`+
				testRepoURL+`","ref":"`+testRepoCommit+`","credentialRef":{"name":"`+own+`","key":"authorization"`+tc.extra+`}}]}}`), &spec))
			api, _ := newKubeServer(t, reply(200, agentObject(testRunName, "u", time.Now(), ptr(true), spec)))
			got, err := api.get(t.Context(), testRunName)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.matches("sample", testRepoURL, testRepoCommit, own, false))
		})
	}
}

func TestAgentAPIRemove(t *testing.T) {
	t.Parallel()
	t.Run("an empty uid sends nothing", func(t *testing.T) {
		t.Parallel()
		api, rec := newKubeServer(t, reply(200, `{}`))
		require.ErrorIs(t, api.remove(t.Context(), testRunName, ""), errAgentRefused)
		assert.Zero(t, rec.count(), "never delete without the uid precondition")
	})
	t.Run("a replaced agent (409 on the precondition) is not deleted and is success", func(t *testing.T) {
		t.Parallel()
		api, rec := newKubeServer(t, reply(409, statusBody(409, "Conflict", "Precondition failed: UID in precondition")))
		require.NoError(t, api.remove(t.Context(), testRunName, "old-uid"))
		assert.Equal(t, 1, rec.count())
	})
}

func TestAgentAPIContext(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	api, _ := newKubeServer(t, func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		// Returning would answer 200, and the client can still receive it while it closes the connection.
		panic(http.ErrAbortHandler)
	})
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-started
		cancel()
	}()
	_, err := api.get(ctx, testRunName)
	require.ErrorIs(t, err, errBackend)
	require.ErrorIs(t, err, context.Canceled)
	assert.NotContains(t, err.Error(), "127.0.0.1")
}

// kagentFirstStatus is the status kagent v1.1.1 writes first for an Agent whose golden snapshot is not
// built yet (go/core/internal/controller/status.go:34-55): every condition set, Ready False with reason
// ActorTemplatePending, no latestSuccessfulRevision. A failed build writes Ready False with a failure reason
// (or Blocked) and the same absence.
func kagentFirstStatus(name string, created time.Time, readyReason string) string {
	at := created.Add(2 * time.Second).UTC().Format(time.RFC3339)
	cond := func(t, status, reason string) string {
		return `{"type":"` + t + `","status":"` + status + `","reason":"` + reason + `","message":"m","observedGeneration":1,"lastTransitionTime":"` + at + `"}`
	}
	spec, _ := json.Marshal(thinSpec("sample", testRepoURL, testRepoCommit, "", false))
	return `{"metadata":{"name":"` + name + `","uid":"u","creationTimestamp":"` + created.UTC().Format(time.RFC3339) + `"},` +
		`"spec":` + string(spec) + `,"status":{"observedGeneration":1,"desiredRevision":"rev-1","conditions":[` +
		cond("Accepted", "True", "Accepted") + `,` + cond("EgressPoliciesApplied", "True", "Applied") + `,` + cond("ResolvedRefs", "True", "Resolved") + `,` +
		cond("Compatible", "True", "Compatible") + `,` + cond("Ready", "False", readyReason) + `]}}`
}

func TestAgentAPIGetNeverReadyAndDeleting(t *testing.T) {
	t.Parallel()
	created := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	thin := thinSpec("sample", testRepoURL, testRepoCommit, "", false)
	// An Agent that was Ready (its latestSuccessfulRevision is set) and flipped back to not Ready.
	flipped := func(after time.Duration) string {
		return agentObjectWith(testRunName, "u", created, created.Add(after), false, true, ptr(false), thin)
	}
	for _, tc := range []struct {
		name         string
		body         string
		never, ready bool
		deleting     bool
	}{
		{"no status yet", agentObject(testRunName, "u", created, nil, thin), true, false, false},
		{"not Ready since it was created", agentObject(testRunName, "u", created, ptr(false), thin), true, false, false},
		{"kagent's first status, ActorTemplatePending", kagentFirstStatus(testRunName, created, "ActorTemplatePending"), true, false, false},
		{"kagent's first status of a failed build", kagentFirstStatus(testRunName, created, "ActorTemplateRejected"), true, false, false},
		{"kagent's first status, blocked earlier", kagentFirstStatus(testRunName, created, "Blocked"), true, false, false},
		{"not Ready a long time after creation, never Ready", agentObjectWith(testRunName, "u", created, created.Add(3*time.Hour), false, false, ptr(false), thin), true, false, false},
		{"Ready", agentObject(testRunName, "u", created, ptr(true), thin), false, true, false},
		{"Ready then not Ready 20 seconds after creation", flipped(20 * time.Second), false, false, false},
		{"Ready then not Ready 5 seconds after creation", flipped(5 * time.Second), false, false, false},
		{"Ready then not Ready hours later", flipped(3 * time.Hour), false, false, false},
		{"being deleted", agentObjectWith(testRunName, "u", created, time.Time{}, true, true, ptr(true), thin), false, true, true},
		{"being deleted and not Ready", agentObjectWith(testRunName, "u", created, time.Time{}, true, false, ptr(false), thin), true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api, _ := newKubeServer(t, reply(200, tc.body))
			got, err := api.get(t.Context(), testRunName)
			require.NoError(t, err)
			assert.Equal(t, tc.never, got.NeverReady)
			assert.Equal(t, tc.ready, got.Ready)
			assert.Equal(t, tc.deleting, got.Deleting)
		})
	}
}

// TestAgentAPINeverReadyFailsClosed: only positive evidence makes an Agent never Ready. Every other shape
// of status is possibly once Ready, so the not-Ready deadline and rule never act on it.
func TestAgentAPINeverReadyFailsClosed(t *testing.T) {
	t.Parallel()
	created := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	spec, err := json.Marshal(thinSpec("sample", testRepoURL, testRepoCommit, "", false))
	require.NoError(t, err)
	agent := func(status string) string {
		return `{"metadata":{"name":"` + testRunName + `","uid":"u","creationTimestamp":"` + created.Format(time.RFC3339) + `"},"spec":` + string(spec) + status + `}`
	}
	ready := func(status, reason string) string {
		return `{"type":"Accepted","status":"True","reason":"Accepted"},{"type":"Ready","status":"` + status + `","reason":"` + reason + `"}`
	}
	conditions := func(list string) string { return `,"status":{"conditions":[` + list + `]}` }
	withRevision := func(list string) string {
		return `,"status":{"latestSuccessfulRevision":"rev-1","conditions":[` + list + `]}`
	}
	cases := []struct {
		name  string
		body  string
		never bool
	}{
		{"no status field", agent(``), true},
		{"an empty status", agent(`,"status":{}`), true},
		{"no conditions, only a desired revision", agent(`,"status":{"desiredRevision":"rev-1"}`), true},
		{"Ready=False with no reason", agent(conditions(ready("False", ""))), false},
		{"Ready=False with an unrecognised reason", agent(conditions(ready("False", "SomethingNew"))), false},
		{"Ready=False with a known reason in another case", agent(conditions(ready("False", "actortemplatepending"))), false},
		{"Ready=Unknown", agent(conditions(ready("Unknown", "ActorTemplatePending"))), false},
		{"Ready with no status", agent(conditions(ready("", "ActorTemplatePending"))), false},
		{"conditions but no Ready", agent(conditions(`{"type":"Accepted","status":"True"}`)), false},
		{"Ready=True", agent(conditions(ready("True", "Ready"))), false},
		{"a known reason after the Agent was Ready", agent(withRevision(ready("False", "ActorTemplatePending"))), false},
		{"an unrecognised reason after the Agent was Ready", agent(withRevision(ready("False", "SomethingNew"))), false},
		{"a revision and no conditions", agent(`,"status":{"latestSuccessfulRevision":"rev-1"}`), false},
	}
	for _, reason := range preReadyReasons {
		cases = append(cases, struct {
			name  string
			body  string
			never bool
		}{"Ready=False for " + reason, agent(conditions(ready("False", reason))), true})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api, _ := newKubeServer(t, reply(200, tc.body))
			got, err := api.get(t.Context(), testRunName)
			require.NoError(t, err)
			assert.Equal(t, tc.never, got.NeverReady)
			assert.False(t, got.Ready && got.NeverReady)
		})
	}
}

// listBody renders one page of an Agent list; items are rendered objects, token the continue value.
func listBody(token string, items ...string) string {
	return `{"apiVersion":"api.kagent.dev/v1alpha3","kind":"AgentList","metadata":{"continue":"` + token + `"},"items":[` + strings.Join(items, ",") + `]}`
}

func runName(n int) string {
	return "dd-run-" + strings.Repeat("0", 16) + strconv.FormatInt(int64(0x1000+n), 16)
}

func TestAgentAPIList(t *testing.T) {
	t.Parallel()
	const collection = "/apis/api.kagent.dev/v1alpha3/namespaces/kagent/agents"
	created := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	thin := thinSpec("sample", testRepoURL, testRepoCommit, "", false)
	run := func(n int, ready bool) string {
		return agentObject(runName(n), "uid-"+strconv.Itoa(n), created, ptr(ready), thin)
	}
	release := agentObject("sample", "uid-sample", created.Add(-48*time.Hour), ptr(false), map[string]any{"type": "Declarative"})

	t.Run("one page: only run Agents come back, decoded as get decodes them", func(t *testing.T) {
		t.Parallel()
		api, rec := newKubeServer(t, reply(200, listBody("", run(1, true), release, run(2, false))))
		got, err := api.list(t.Context())
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Equal(t, runName(1), got[0].Name)
		assert.Equal(t, "uid-1", got[0].UID)
		assert.True(t, got[0].Ready)
		assert.True(t, got[0].Thin)
		assert.Equal(t, runName(2), got[1].Name)
		assert.False(t, got[1].Ready)
		assert.True(t, got[1].NeverReady)
		reqs := rec.all()
		require.Len(t, reqs, 1)
		assert.Equal(t, http.MethodGet, reqs[0].Method)
		assert.Equal(t, collection, reqs[0].Path)
		assert.Equal(t, "limit=100", reqs[0].Query)
		assert.Equal(t, "Bearer "+testKubeToken, reqs[0].Authorization)
		assert.Empty(t, reqs[0].Body)
	})

	t.Run("two pages follow the continue next, escaped", func(t *testing.T) {
		t.Parallel()
		const next = "abc/+=&x y"
		api, rec := newKubeServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("continue") == "" {
				_, _ = io.WriteString(w, listBody(next, run(1, true)))
				return
			}
			assert.Equal(t, next, r.URL.Query().Get("continue"))
			_, _ = io.WriteString(w, listBody("", run(2, true)))
		})
		got, err := api.list(t.Context())
		require.NoError(t, err)
		assert.Len(t, got, 2)
		require.Equal(t, 2, rec.count())
		assert.Equal(t, "limit=100&continue="+url.QueryEscape(next), rec.all()[1].Query)
	})

	t.Run("an empty list is no Agents and no error", func(t *testing.T) {
		t.Parallel()
		api, _ := newKubeServer(t, reply(200, listBody("")))
		got, err := api.list(t.Context())
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("ten pages are read, an eleventh is refused", func(t *testing.T) {
		t.Parallel()
		var pages atomic.Int32
		api, _ := newKubeServer(t, func(w http.ResponseWriter, _ *http.Request) {
			n := int(pages.Add(1))
			next := "more"
			if n == listMaxPages {
				next = ""
			}
			_, _ = io.WriteString(w, listBody(next, run(n, true)))
		})
		got, err := api.list(t.Context())
		require.NoError(t, err)
		assert.Len(t, got, listMaxPages)

		endless, rec := newKubeServer(t, reply(200, listBody("more", run(1, true))))
		got, err = endless.list(t.Context())
		require.ErrorIs(t, err, errBackend)
		assert.Nil(t, got)
		assert.Equal(t, listMaxPages, rec.count())
	})

	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"an undecodable run item", 200, listBody("", run(1, true), `{"metadata":{"name":"`+runName(2)+`","uid":"u","creationTimestamp":"yesterday"}}`), errBackend},
		{"a run item with no uid", 200, listBody("", `{"metadata":{"name":"`+runName(2)+`","creationTimestamp":"2026-12-20T10:00:00Z"}}`), errBackend},
		{"an item that is not an object", 200, listBody("", `"x"`), errBackend},
		{"a body that is not a list", 200, `not json`, errBackend},
		{"a page over the cap", 200, listBody("", run(1, true)) + strings.Repeat(" ", maxListReply), errBackend},
		{"forbidden", 403, statusBody(403, "Forbidden", "agents is forbidden: User \"system:serviceaccount:kagent:x\" cannot list"), errAgentRefused},
		{"server error", 500, statusBody(500, "InternalError", "secret detail"), errBackend},
		{"an expired continue token", 410, statusBody(410, "Expired", "too old"), errBackend},
	} {
		t.Run(tc.name+" returns an error and no items", func(t *testing.T) {
			t.Parallel()
			api, _ := newKubeServer(t, reply(tc.status, tc.body))
			got, err := api.list(t.Context())
			require.ErrorIs(t, err, tc.want)
			assert.Nil(t, got)
			assert.NotContains(t, err.Error(), "secret detail")
			assert.NotContains(t, err.Error(), "system:serviceaccount")
		})
	}

	t.Run("a later page that fails discards the earlier one", func(t *testing.T) {
		t.Parallel()
		api, _ := newKubeServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("continue") == "" {
				_, _ = io.WriteString(w, listBody("t", run(1, true)))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
		})
		got, err := api.list(t.Context())
		require.ErrorIs(t, err, errBackend)
		assert.Nil(t, got)
	})

	t.Run("the credential is read on every request", func(t *testing.T) {
		t.Parallel()
		var reads atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("continue") == "" {
				_, _ = io.WriteString(w, listBody("t", run(1, true)))
				return
			}
			_, _ = io.WriteString(w, listBody("", run(2, true)))
		}))
		t.Cleanup(srv.Close)
		api, err := NewAgentAPI(srv.Client(), srv.URL, func() (string, error) {
			reads.Add(1)
			return testKubeToken, nil
		})
		require.NoError(t, err)
		_, err = api.list(t.Context())
		require.NoError(t, err)
		assert.Equal(t, int32(2), reads.Load())
	})

	t.Run("no credential is no request", func(t *testing.T) {
		t.Parallel()
		api, rec := newKubeServer(t, reply(200, listBody("")))
		api.credential = func() (string, error) { return "", errors.New("gone") }
		got, err := api.list(t.Context())
		require.ErrorIs(t, err, errBackend)
		assert.Nil(t, got)
		assert.Zero(t, rec.count())
	})
}

func TestAgentStateDeleting(t *testing.T) {
	t.Parallel()
	created := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	thin := thinSpec("sample", testRepoURL, testRepoCommit, "", false)
	body := listBody("", agentObjectWith(runName(1), "u", created, created, true, true, ptr(true), thin))
	api, _ := newKubeServer(t, reply(200, body))
	got, err := api.list(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.True(t, got[0].Deleting)
}
