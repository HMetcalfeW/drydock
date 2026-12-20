package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
	return agentObjectWith(name, uid, created, time.Time{}, false, ready, spec)
}

// agentObjectWith also sets when the Ready condition last changed (zero: at creation) and whether the Agent
// is being deleted.
func agentObjectWith(name, uid string, created, changed time.Time, deleting bool, ready *bool, spec any) string {
	if changed.IsZero() {
		changed = created
	}
	meta := map[string]any{"name": name, "namespace": agentNamespace, "uid": uid, "creationTimestamp": created.UTC().Format(time.RFC3339)}
	if deleting {
		meta["deletionTimestamp"] = changed.UTC().Format(time.RFC3339)
	}
	obj := map[string]any{"apiVersion": agentAPIVersion, "kind": "Agent", "metadata": meta, "spec": spec}
	if ready != nil {
		status := "False"
		if *ready {
			status = "True"
		}
		obj["status"] = map[string]any{"conditions": []any{
			map[string]any{"type": "Accepted", "status": "True"},
			map[string]any{"type": "Ready", "status": status, "lastTransitionTime": changed.UTC().Format(time.RFC3339)},
		}}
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
	thin := thinSpec("sample", testRepoURL, testRepoCommit)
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
			return a.create(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit)
		}, seen{Method: http.MethodPost, Path: collection, ContentType: "application/json", Accept: "application/json"}},
		{"canary", 422, policyDenial("found: labels"), func(a *AgentAPI) error {
			return a.admissionEnforcing(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit)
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
	require.NoError(t, api.create(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit))
	require.NoError(t, api.admissionEnforcing(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit))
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
			err = api.create(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit)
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
			createErr := api.create(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit)
			canaryErr := api.admissionEnforcing(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit)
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
	agent := agentObject(testRunName, "u", created, ptr(true), thinSpec("sample", testRepoURL, testRepoCommit))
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
			require.ErrorIs(t, api.create(t.Context(), name, "sample", testRepoURL, testRepoCommit), errNotRunAgent, "create")
			require.ErrorIs(t, api.admissionEnforcing(t.Context(), name, "sample", testRepoURL, testRepoCommit), errNotRunAgent, "canary")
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
			err := api.admissionEnforcing(t.Context(), testRunName, "sample", testRepoURL, testRepoCommit)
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
	thin := thinSpec("sample", testRepoURL, testRepoCommit)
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
		{"a credential on the repository", agentObject(testRunName, "u", created, ptr(true), map[string]any{
			"template": map[string]any{"ref": map[string]any{"name": "sample"}}, "harnessRef": map[string]any{"name": "kagent-default"},
			"workspace": map[string]any{"repositories": []any{map[string]any{"url": testRepoURL, "ref": testRepoCommit, "credentialRef": map[string]any{"name": "x"}}}},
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
			assert.Equal(t, tc.thin, got.matches("sample", testRepoURL, testRepoCommit), "only a spec with no unknown key is reused")
		})
	}
}

func TestAgentAPIStateMatches(t *testing.T) {
	t.Parallel()
	good := func() agentState {
		return agentState{Thin: true, Spec: thinSpec("sample", testRepoURL, testRepoCommit)}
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
			assert.Equal(t, tc.want, s.matches("sample", testRepoURL, testRepoCommit))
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

func TestAgentAPIGetNeverReadyAndDeleting(t *testing.T) {
	t.Parallel()
	created := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	thin := thinSpec("sample", testRepoURL, testRepoCommit)
	noTransition := strings.Replace(agentObject(testRunName, "u", created, ptr(false), thin), `"lastTransitionTime"`, `"seen"`, 1)
	badTransition := strings.Replace(agentObject(testRunName, "u", created, ptr(false), thin), `"lastTransitionTime":"2026-12-20T10:00:00Z"`, `"lastTransitionTime":"later"`, 1)
	for _, tc := range []struct {
		name         string
		body         string
		never, ready bool
		deleting     bool
	}{
		{"no status yet", agentObject(testRunName, "u", created, nil, thin), true, false, false},
		{"not Ready since it was created", agentObject(testRunName, "u", created, ptr(false), thin), true, false, false},
		{"first marked not Ready inside the grace", agentObjectWith(testRunName, "u", created, created.Add(neverReadyGrace), false, ptr(false), thin), true, false, false},
		{"not Ready after a change long after creation", agentObjectWith(testRunName, "u", created, created.Add(neverReadyGrace+time.Second), false, ptr(false), thin), false, false, false},
		{"not Ready after hours", agentObjectWith(testRunName, "u", created, created.Add(3*time.Hour), false, ptr(false), thin), false, false, false},
		{"Ready", agentObject(testRunName, "u", created, ptr(true), thin), false, true, false},
		{"a Ready=False with no transition time proves nothing", noTransition, false, false, false},
		{"a Ready=False with an unreadable transition time proves nothing", badTransition, false, false, false},
		{"being deleted", agentObjectWith(testRunName, "u", created, time.Time{}, true, ptr(true), thin), false, true, true},
		{"being deleted and not Ready", agentObjectWith(testRunName, "u", created, time.Time{}, true, ptr(false), thin), true, false, true},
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
