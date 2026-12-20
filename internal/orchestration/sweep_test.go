package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var sweepNow = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

// sweepAgent is a listed Agent of the given age. A Ready Agent was Ready; a not Ready one never was.
func sweepAgent(n int, age time.Duration, ready bool) agentState {
	return agentState{Name: runName(n), UID: "uid-" + strconv.Itoa(n), Created: sweepNow.Add(-age), Ready: ready, NeverReady: !ready, Thin: true}
}

func names(rs []removal) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Agent.Name)
	}
	return out
}

func rules(rs []removal) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Rule)
	}
	return out
}

// many returns n Ready Agents numbered from first, the k-th of them age(k) old.
func many(first, n int, age func(k int) time.Duration) []agentState {
	out := make([]agentState, n)
	for k := range out {
		out[k] = sweepAgent(first+k, age(k), true)
	}
	return out
}

func markDeleting(agents []agentState) []agentState {
	for i := range agents {
		agents[i].Deleting = true
	}
	return agents
}

func repeat(rule string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = rule
	}
	return out
}

func TestSweepPlan(t *testing.T) {
	t.Parallel()
	older := func(k int) time.Duration { return time.Duration(10+k) * time.Minute } // k=0 is the youngest
	same := func(d time.Duration) func(int) time.Duration { return func(int) time.Duration { return d } }
	cat := slices.Concat[[]agentState]
	one := func(a agentState) []agentState { return []agentState{a} }
	with := func(a agentState, edit func(*agentState)) agentState { edit(&a); return a }
	wasReady := func(a *agentState) { a.NeverReady = false }
	deleting := func(a *agentState) { a.Deleting = true }
	ancient := time.Duration(90) * time.Hour

	for _, tc := range []struct {
		name      string
		agents    []agentState
		wantNames []string
		wantRules []string
	}{
		{"not ready at exactly the grace goes", one(sweepAgent(1, runGrace, false)), []string{runName(1)}, []string{ruleNotReady}},
		{"not ready a second under the grace stays", one(sweepAgent(1, runGrace-time.Second, false)), nil, nil},
		{"ready at the grace stays", one(sweepAgent(1, runGrace, true)), nil, nil},
		{"never ready for 30 hours goes as not ready", one(sweepAgent(1, 30*time.Hour, false)), []string{runName(1)}, []string{ruleNotReady}},
		{"an Agent that was Ready and is rebuilding is spared by rule one", one(with(sweepAgent(1, time.Hour, false), wasReady)), nil, nil},
		{"an Agent that was Ready and is rebuilding goes at a day", one(with(sweepAgent(1, runMaxAge, false), wasReady)), []string{runName(1)}, []string{ruleOld}},
		{"ready at exactly a day goes", one(sweepAgent(1, runMaxAge, true)), []string{runName(1)}, []string{ruleOld}},
		{"ready a second under a day stays", one(sweepAgent(1, runMaxAge-time.Second, true)), nil, nil},
		{"ready at 23h59m with fifteen present stays", many(1, runHighWater, same(runMaxAge-time.Minute)), nil, nil},
		{"fifteen old Agents stay", many(1, runHighWater, older), nil, nil},
		{"the oldest of sixteen goes", many(1, runHighWater+1, older), []string{runName(runHighWater + 1)}, []string{rulePressure}},
		{"the two oldest of seventeen go, oldest first", many(1, 17, older), []string{runName(17), runName(16)}, repeat(rulePressure, 2)},
		{"ties on age break by name", many(1, 17, same(time.Hour)), []string{runName(1), runName(2)}, repeat(rulePressure, 2)},
		{"twenty Agents all under the grace: none", many(1, 20, func(k int) time.Duration { return time.Duration(k) * 15 * time.Second }), nil, nil},
		{"eighteen with four over the grace: three go, never a young one",
			cat(many(1, 4, func(k int) time.Duration { return runGrace + time.Duration(k)*time.Minute }), many(10, 14, same(time.Minute))),
			[]string{runName(4), runName(3), runName(2)}, repeat(rulePressure, 3)},
		{"eighteen with two over the grace: only those two go",
			cat(many(1, 2, func(k int) time.Duration { return runGrace + time.Duration(k)*time.Minute }), many(10, 16, same(time.Minute))),
			[]string{runName(2), runName(1)}, repeat(rulePressure, 2)},
		{"rule one's removals count toward the high water",
			cat(many(1, 15, older), one(sweepAgent(20, 2*runGrace, false)), one(sweepAgent(21, 3*runGrace, false))),
			[]string{runName(20), runName(21)}, repeat(ruleNotReady, 2)},
		{"rule two's removals count toward the high water",
			cat(many(1, 15, older), one(sweepAgent(20, runMaxAge, true))),
			[]string{runName(20)}, []string{ruleOld}},
		{"an Agent being deleted is never chosen, whatever its age",
			cat(many(1, runHighWater, older), one(with(sweepAgent(50, 48*time.Hour, false), deleting))), nil, nil},
		{"Agents being deleted are not counted toward the high water",
			cat(many(1, runHighWater, older), markDeleting(many(40, 5, same(time.Hour)))), nil, nil},
		{"a creation time in the future matches no rule", one(sweepAgent(1, -time.Hour, false)), nil, nil},
		{"a creation time in the future still counts toward the high water",
			cat(many(1, runHighWater, older), one(sweepAgent(20, -time.Hour, true))), []string{runName(15)}, []string{rulePressure}},
		{"a release Agent is never chosen however old and not ready",
			[]agentState{{Name: "sample", UID: "u", Created: sweepNow.Add(-ancient), NeverReady: true}}, nil, nil},
		{"nor a name that only looks like a run name", []agentState{
			{Name: "dd-run-0123456789ABCDEF0123", UID: "u", Created: sweepNow.Add(-ancient), NeverReady: true},
			{Name: "dd-run-0123456789abcdef0123-x", UID: "u", Created: sweepNow.Add(-ancient), NeverReady: true},
			{Name: "xdd-run-0123456789abcdef0123", UID: "u", Created: sweepNow.Add(-ancient), NeverReady: true},
		}, nil, nil},
		{"no Agents, no removals", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := sweepPlan(sweepNow, tc.agents)
			assert.Equal(t, tc.wantNames, names(got))
			assert.Equal(t, tc.wantRules, rules(got))
			for _, r := range got {
				assert.GreaterOrEqual(t, sweepNow.Sub(r.Agent.Created), runGrace, "nothing under the grace is ever chosen")
				assert.True(t, isRunAgentName(r.Agent.Name))
				assert.False(t, r.Agent.Deleting)
			}
		})
	}
}

func TestSweepConstants(t *testing.T) {
	t.Parallel()
	assert.Equal(t, time.Minute, sweepInterval)
	assert.Equal(t, 6*time.Minute, runGrace)
	assert.Greater(t, runGrace, runReadyDeadline, "the request path's deadline comes first")
	assert.Equal(t, 24*time.Hour, runMaxAge)
	assert.Equal(t, 15, runHighWater)
}

// TestSweepConstantsMatchQuota ties runHighWater to the quota it was sized for: twenty per-request slots,
// the release's agents plus 24.
func TestSweepConstantsMatchQuota(t *testing.T) {
	t.Parallel()
	const perRequestSlots = 20
	data, err := os.ReadFile("../../charts/drydock/templates/security/quota.yaml")
	require.NoError(t, err)
	assert.Contains(t, string(data), "add (len .Values.agents) 24", "the quota changed: revisit runHighWater")
	assert.Less(t, runHighWater, perRequestSlots, "the sweep keeps room under the quota")
	assert.LessOrEqual(t, perRequestSlots-runHighWater, 5)
}

// ---- passes against a fake API server -----------------------------------------------------------------

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// sweepCluster is a fake API server holding Agents. It answers list and uid-preconditioned delete.
type sweepCluster struct {
	mu         sync.Mutex
	agents     map[string]agentState
	failList   int
	failDelete map[string]bool
	swapUIDs   bool // replace every Agent after each list, as a recreate between list and delete does
	vanish     bool // remove every Agent after each list, as another deleter does
	lists      atomic.Int32
}

func newSweepCluster(agents ...agentState) *sweepCluster {
	c := &sweepCluster{agents: map[string]agentState{}, failDelete: map[string]bool{}}
	for _, a := range agents {
		c.agents[a.Name] = a
	}
	return c
}

func (c *sweepCluster) has(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.agents[name]
	return ok
}

func (c *sweepCluster) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.agents)
}

func (c *sweepCluster) handle(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	const collection = "/apis/api.kagent.dev/v1alpha3/namespaces/kagent/agents"
	switch {
	case r.Method == http.MethodGet && r.URL.Path == collection:
		c.lists.Add(1)
		if c.failList > 0 {
			c.failList--
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, statusBody(500, "InternalError", "secret server detail"))
			return
		}
		var items []string
		for _, name := range slices.Sorted(maps.Keys(c.agents)) {
			a := c.agents[name]
			ready := a.Ready
			items = append(items, agentObjectWith(a.Name, a.UID, a.Created, a.Created, a.Deleting, a.Ready || !a.NeverReady, &ready, thinSpec("sample", testRepoURL, testRepoCommit)))
		}
		_, _ = io.WriteString(w, listBody("", items...))
		if c.vanish {
			clear(c.agents)
		}
		if c.swapUIDs {
			for name, a := range c.agents {
				a.UID += "-replaced"
				c.agents[name] = a
			}
		}
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, collection+"/"):
		name := strings.TrimPrefix(r.URL.Path, collection+"/")
		var opts struct {
			Preconditions struct {
				UID string `json:"uid"`
			} `json:"preconditions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&opts)
		a, ok := c.agents[name]
		switch {
		case !ok:
			w.WriteHeader(http.StatusNotFound)
		case c.failDelete[name]:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, statusBody(500, "InternalError", "secret server detail"))
		case opts.Preconditions.UID != a.UID:
			w.WriteHeader(http.StatusConflict)
		default:
			delete(c.agents, name)
			_, _ = io.WriteString(w, `{}`)
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// sweepEnv is a Sweeper over a fake cluster with a fixed clock and a hand-driven ticker.
type sweepEnv struct {
	cluster *sweepCluster
	rec     *recorder
	sweeper *Sweeper
	logs    *syncBuffer
	ticks   chan time.Time
	stopped atomic.Bool
}

func newSweepEnv(t *testing.T, agents ...agentState) *sweepEnv {
	t.Helper()
	e := &sweepEnv{cluster: newSweepCluster(agents...), logs: &syncBuffer{}, ticks: make(chan time.Time)}
	api, rec := newKubeServer(t, e.cluster.handle)
	e.rec = rec
	e.sweeper = NewSweeper(api, slog.New(slog.NewJSONHandler(e.logs, nil)))
	e.sweeper.now = func() time.Time { return sweepNow }
	e.sweeper.ticker = func(d time.Duration) (<-chan time.Time, func()) {
		assert.Equal(t, sweepInterval, d)
		return e.ticks, func() { e.stopped.Store(true) }
	}
	return e
}

func (e *sweepEnv) methods() []string {
	var out []string
	for _, r := range e.rec.all() {
		out = append(out, r.Method)
	}
	return out
}

// run starts Run and returns a stop that cancels it and waits for it to return.
func (e *sweepEnv) run(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.sweeper.Run(ctx)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("Run did not return after its context ended")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func TestSweeperPass(t *testing.T) {
	t.Parallel()

	t.Run("deletes by the rules, each with the listed uid, and logs one line each", func(t *testing.T) {
		t.Parallel()
		stuck := sweepAgent(1, 7*time.Minute, false)
		fresh := sweepAgent(2, 2*time.Minute, false)
		ready := sweepAgent(3, time.Hour, true)
		old := sweepAgent(4, 25*time.Hour, true)
		e := newSweepEnv(t, stuck, fresh, ready, old)
		e.sweeper.pass(t.Context())

		assert.False(t, e.cluster.has(stuck.Name))
		assert.False(t, e.cluster.has(old.Name))
		assert.True(t, e.cluster.has(fresh.Name))
		assert.True(t, e.cluster.has(ready.Name))
		var deletes []seen
		for _, r := range e.rec.all() {
			if r.Method == http.MethodDelete {
				deletes = append(deletes, r)
			}
		}
		require.Len(t, deletes, 2)
		for _, d := range deletes {
			name := d.Path[strings.LastIndex(d.Path, "/")+1:]
			want := map[string]string{stuck.Name: stuck.UID, old.Name: old.UID}[name]
			require.NotEmpty(t, want, "only the chosen Agents are deleted")
			assert.JSONEq(t, `{"apiVersion":"v1","kind":"DeleteOptions","preconditions":{"uid":"`+want+`"}}`, d.Body)
		}
		byAgent := map[any]map[string]any{}
		for l := range strings.SplitSeq(strings.TrimSpace(e.logs.String()), "\n") {
			var m map[string]any
			require.NoError(t, json.Unmarshal([]byte(l), &m))
			assert.Equal(t, "pass", m["func"])
			byAgent[m["agent"]] = m
		}
		require.Len(t, byAgent, 2)
		assert.Equal(t, ruleNotReady, byAgent[stuck.Name]["rule"])
		assert.Equal(t, ruleOld, byAgent[old.Name]["rule"])
		assert.NotEmpty(t, byAgent[stuck.Name]["age"])
	})

	t.Run("a quiet pass logs nothing and only lists", func(t *testing.T) {
		t.Parallel()
		e := newSweepEnv(t, sweepAgent(1, time.Hour, true), sweepAgent(2, time.Minute, false))
		e.sweeper.pass(t.Context())
		assert.Equal(t, []string{http.MethodGet}, e.methods())
		assert.Empty(t, e.logs.String())
	})

	t.Run("pressure picks the oldest over the grace and never a young one", func(t *testing.T) {
		t.Parallel()
		agents := slices.Concat(
			many(1, 17, func(k int) time.Duration { return time.Duration(10+k) * time.Minute }),
			many(30, 4, func(int) time.Duration { return time.Minute }))
		e := newSweepEnv(t, agents...)
		e.sweeper.pass(t.Context())
		// 21 listed, six over the high water; seventeen are old enough, so the six oldest go.
		assert.Equal(t, runHighWater, e.cluster.count())
		for n := 12; n <= 17; n++ {
			assert.False(t, e.cluster.has(runName(n)), "the oldest go: %d", n)
		}
		for n := 30; n < 34; n++ {
			assert.True(t, e.cluster.has(runName(n)), "a young Agent stays: %d", n)
		}
	})

	t.Run("a release Agent and a name outside the pattern are never touched", func(t *testing.T) {
		t.Parallel()
		e := newSweepEnv(t)
		e.cluster.agents["sample"] = agentState{Name: "sample", UID: "u-sample", Created: sweepNow.Add(-90 * time.Hour)}
		e.cluster.agents["dd-run-XYZ"] = agentState{Name: "dd-run-XYZ", UID: "u-x", Created: sweepNow.Add(-90 * time.Hour)}
		e.sweeper.pass(t.Context())
		assert.Equal(t, 2, e.cluster.count())
		assert.Equal(t, []string{http.MethodGet}, e.methods())
	})

	t.Run("an Agent already being deleted is left alone", func(t *testing.T) {
		t.Parallel()
		gone := sweepAgent(1, 48*time.Hour, true)
		gone.Deleting = true
		e := newSweepEnv(t, gone)
		e.sweeper.pass(t.Context())
		assert.Equal(t, []string{http.MethodGet}, e.methods())
	})

	t.Run("an Agent that was Ready and went not Ready is not swept as never Ready", func(t *testing.T) {
		t.Parallel()
		flipped := sweepAgent(1, time.Hour, false)
		flipped.NeverReady = false
		e := newSweepEnv(t, flipped)
		e.sweeper.pass(t.Context())
		assert.True(t, e.cluster.has(flipped.Name))
		assert.Equal(t, []string{http.MethodGet}, e.methods())
	})

	t.Run("a list error deletes nothing and is logged without server text", func(t *testing.T) {
		t.Parallel()
		e := newSweepEnv(t, sweepAgent(1, 48*time.Hour, true))
		e.cluster.failList = 1
		e.sweeper.pass(t.Context())
		assert.True(t, e.cluster.has(runName(1)))
		assert.Equal(t, []string{http.MethodGet}, e.methods())
		out := e.logs.String()
		assert.Contains(t, out, `"step":"list"`)
		assert.Contains(t, out, errBackend.Error())
		assert.NotContains(t, out, "secret server detail")
		assert.NotContains(t, out, testKubeToken)
		assert.Contains(t, out, `"func":"pass"`)
	})

	t.Run("a failed delete is logged and the pass goes on; the next pass retries", func(t *testing.T) {
		t.Parallel()
		a, b, c := sweepAgent(1, 48*time.Hour, true), sweepAgent(2, 49*time.Hour, true), sweepAgent(3, 50*time.Hour, true)
		e := newSweepEnv(t, a, b, c)
		e.cluster.failDelete[b.Name] = true
		e.sweeper.pass(t.Context())
		assert.False(t, e.cluster.has(a.Name))
		assert.True(t, e.cluster.has(b.Name))
		assert.False(t, e.cluster.has(c.Name))
		out := e.logs.String()
		assert.Contains(t, out, `"step":"delete"`)
		assert.Contains(t, out, b.Name)
		assert.NotContains(t, out, "secret server detail")

		e.cluster.failDelete[b.Name] = false
		e.sweeper.pass(t.Context())
		assert.False(t, e.cluster.has(b.Name))
	})

	t.Run("an Agent replaced between the list and the delete is not deleted", func(t *testing.T) {
		t.Parallel()
		e := newSweepEnv(t, sweepAgent(1, 48*time.Hour, true))
		e.cluster.swapUIDs = true
		e.sweeper.pass(t.Context())
		assert.True(t, e.cluster.has(runName(1)), "the uid precondition refused the delete")
		assert.NotContains(t, e.logs.String(), `"step":"delete"`, "a refused precondition is not a failure")
	})

	t.Run("an Agent already gone is success", func(t *testing.T) {
		t.Parallel()
		e := newSweepEnv(t, sweepAgent(1, 48*time.Hour, true))
		e.cluster.vanish = true
		e.sweeper.pass(t.Context())
		assert.Equal(t, []string{http.MethodGet, http.MethodDelete}, e.methods())
		assert.NotContains(t, e.logs.String(), `"step"`, "a 404 on delete is not a failure")
	})

	t.Run("a nil logger is the default one", func(t *testing.T) {
		t.Parallel()
		s := NewSweeper(nil, nil)
		assert.NotNil(t, s.logger)
		ticks, stop := s.ticker(time.Hour)
		defer stop()
		assert.NotNil(t, ticks)
	})
}

// Over many passes the fake sees only GET of the collection and DELETE of run names: no POST, no other
// path, no other host (the fake is the only server the client can reach).
func TestSweeperOnlyListsAndDeletes(t *testing.T) {
	t.Parallel()
	e := newSweepEnv(t, slices.Concat(
		many(1, 20, func(k int) time.Duration { return time.Duration(7+k) * time.Minute }),
		[]agentState{sweepAgent(40, 2*time.Minute, false), sweepAgent(41, 30*time.Hour, true)})...)
	e.cluster.agents["sample"] = agentState{Name: "sample", UID: "u", Created: sweepNow.Add(-90 * time.Hour)}
	for range 5 {
		e.sweeper.pass(t.Context())
	}
	const collection = "/apis/api.kagent.dev/v1alpha3/namespaces/kagent/agents"
	var deletes int
	for _, r := range e.rec.all() {
		switch r.Method {
		case http.MethodGet:
			assert.Equal(t, collection, r.Path)
		case http.MethodDelete:
			deletes++
			require.True(t, strings.HasPrefix(r.Path, collection+"/"+runNamePrefix), r.Path)
		default:
			t.Errorf("the sweep sent %s %s", r.Method, r.Path)
		}
		assert.Equal(t, "Bearer "+testKubeToken, r.Authorization)
	}
	assert.Positive(t, deletes)
	assert.True(t, e.cluster.has("sample"))
	// Fifteen run Agents remain: the young not-ready one is under the grace, the rest are pressure victims.
	assert.Equal(t, runHighWater+1, e.cluster.count(), "fifteen run Agents and the release Agent")
	assert.True(t, e.cluster.has(runName(40)), "an Agent under the grace survives")
}

// The sweeper has no path to send a message: its fields are the Agent client, a clock, a ticker and a
// logger, and sweep.go calls only the client's list and remove.
func TestSweeperHasNoPathToSend(t *testing.T) {
	t.Parallel()
	got := map[string]string{}
	for f := range reflect.TypeFor[Sweeper]().Fields() {
		got[f.Name] = f.Type.String()
	}
	assert.Equal(t, map[string]string{
		"api":    "*orchestration.AgentAPI",
		"now":    "func() time.Time",
		"ticker": "func(time.Duration) (<-chan time.Time, func())",
		"logger": "*slog.Logger",
	}, got)

	file, err := parser.ParseFile(token.NewFileSet(), "sweep.go", nil, 0)
	require.NoError(t, err)
	for _, imp := range file.Imports {
		assert.NotContains(t, []string{`"net/http"`, `"encoding/json"`, `"net"`, `"net/url"`}, imp.Path.Value, "sweep.go builds no request")
	}
	used := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "api" {
				used[sel.Sel.Name] = true
			}
		}
		return true
	})
	assert.Equal(t, map[string]bool{"list": true, "remove": true}, used, "the sweep calls only list and remove on the Agent client")
}

// ---- Run ------------------------------------------------------------------------------------------------

func TestSweeperRun(t *testing.T) {
	t.Parallel()

	t.Run("one pass at once, then one per tick, and the ticker is stopped on return", func(t *testing.T) {
		t.Parallel()
		e := newSweepEnv(t, sweepAgent(1, 48*time.Hour, true))
		stop := e.run(t)
		require.Eventually(t, func() bool { return e.cluster.lists.Load() == 1 }, 5*time.Second, time.Millisecond, "the first pass runs before any tick")
		for want := int32(2); want <= 4; want++ {
			e.ticks <- sweepNow
			require.Eventually(t, func() bool { return e.cluster.lists.Load() == want }, 5*time.Second, time.Millisecond)
		}
		stop()
		assert.True(t, e.stopped.Load())
		assert.Equal(t, int32(4), e.cluster.lists.Load(), "no pass after the context ended")
		assert.Zero(t, e.cluster.count())
	})

	t.Run("a context that is already over runs no pass", func(t *testing.T) {
		t.Parallel()
		e := newSweepEnv(t, sweepAgent(1, 48*time.Hour, true))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		e.sweeper.Run(ctx)
		assert.Zero(t, e.rec.count())
		assert.True(t, e.stopped.Load())
	})

	t.Run("it returns when the context ends in the middle of a call, without a failure line", func(t *testing.T) {
		t.Parallel()
		e := newSweepEnv(t)
		started := make(chan struct{})
		var once sync.Once
		api, _ := newKubeServer(t, func(_ http.ResponseWriter, r *http.Request) {
			once.Do(func() { close(started) })
			<-r.Context().Done()
		})
		e.sweeper.api = api
		stop := e.run(t)
		<-started
		stop()
		assert.NotContains(t, e.logs.String(), "failed")
	})

	t.Run("a panic in one pass is logged and the next pass runs", func(t *testing.T) {
		t.Parallel()
		e := newSweepEnv(t, sweepAgent(1, 48*time.Hour, true))
		var calls atomic.Int32
		e.sweeper.now = func() time.Time {
			if calls.Add(1) == 1 {
				panic("boom")
			}
			return sweepNow
		}
		e.run(t)
		require.Eventually(t, func() bool { return strings.Contains(e.logs.String(), "panicked") }, 5*time.Second, time.Millisecond)
		assert.True(t, e.cluster.has(runName(1)), "the panicking pass deleted nothing")
		e.ticks <- sweepNow
		require.Eventually(t, func() bool { return !e.cluster.has(runName(1)) }, 5*time.Second, time.Millisecond)
	})

	t.Run("a list error does not stop the loop", func(t *testing.T) {
		t.Parallel()
		e := newSweepEnv(t, sweepAgent(1, 48*time.Hour, true))
		e.cluster.failList = 1
		e.run(t)
		require.Eventually(t, func() bool { return strings.Contains(e.logs.String(), `"step":"list"`) }, 5*time.Second, time.Millisecond)
		assert.True(t, e.cluster.has(runName(1)))
		e.ticks <- sweepNow
		require.Eventually(t, func() bool { return !e.cluster.has(runName(1)) }, 5*time.Second, time.Millisecond)
	})
}
