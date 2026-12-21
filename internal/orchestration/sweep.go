package orchestration

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"time"
)

// The lifetimes of per-request Agents. They are constants on purpose: one place to change them, no flag or
// environment variable. runHighWater is sized for the quota (the release's agents plus 24, twenty of them
// for per-request Agents, charts/drydock/templates/security/quota.yaml); TestSweepConstantsMatchQuota fails
// when the quota's text changes, so the two move together.
const (
	// sweepInterval is how often a pass runs; the first runs at start-up.
	sweepInterval = time.Minute
	// sweepPassTimeout bounds one pass (a list of up to listMaxPages pages and its deletes).
	sweepPassTimeout = 30 * time.Second
	// runGrace is the age before which the sweep never deletes an Agent. It is one minute past the request
	// path's own deadline, so a caller who keeps asking gets workspace_failed first.
	runGrace = runReadyDeadline + time.Minute
	// runMaxAge is the age at which any Agent goes, Ready or not.
	runMaxAge = 24 * time.Hour
	// runHighWater is how many Agents remain after the pressure rule (five under the quota of twenty).
	runHighWater = 15
)

// Names of the rules a removal can cite in its log line.
const (
	ruleNotReady = "not_ready"
	ruleOld      = "old"
	rulePressure = "pressure"
)

// removal is one Agent the sweep will delete, and why.
type removal struct {
	Agent agentState
	Rule  string
}

// sweepPlan decides which Agents to delete, from the clock and the listed Agents alone. Nothing younger
// than runGrace is ever chosen, and an Agent already being deleted is neither counted nor chosen.
//  1. not ready: never Ready and at least runGrace old (an Agent that was Ready once may be rebuilding;
//     the other rules still apply to it);
//  2. old: at least runMaxAge old;
//  3. pressure: while more than runHighWater remain, the oldest first (name breaks a tie) among those at
//     least runGrace old.
func sweepPlan(now time.Time, agents []agentState) []removal {
	var out []removal
	var kept []agentState
	for _, a := range agents {
		age := now.Sub(a.Created)
		switch {
		case a.Deleting || !isRunAgentName(a.Name):
		case !a.Ready && a.NeverReady && age >= runGrace:
			out = append(out, removal{a, ruleNotReady})
		case age >= runMaxAge:
			out = append(out, removal{a, ruleOld})
		default:
			kept = append(kept, a)
		}
	}
	over := len(kept) - runHighWater
	if over <= 0 {
		return out
	}
	slices.SortFunc(kept, func(x, y agentState) int {
		return cmp.Or(x.Created.Compare(y.Created), cmp.Compare(x.Name, y.Name))
	})
	for _, a := range kept {
		if over == 0 || now.Sub(a.Created) < runGrace {
			break
		}
		out = append(out, removal{a, rulePressure})
		over--
	}
	return out
}

// Sweeper deletes per-request Agents by the rules above. It holds the Agent client, a clock, a ticker
// source and a logger, and nothing else: no controller client, no caller's bearer, no reference to create.
// It keeps no state between passes; every decision is recomputed from the API server's list.
type Sweeper struct {
	api    *AgentAPI
	now    func() time.Time
	ticker func(time.Duration) (<-chan time.Time, func())
	logger *slog.Logger
}

// NewSweeper returns a Sweeper for api. A nil logger is slog.Default.
func NewSweeper(api *AgentAPI, logger *slog.Logger) *Sweeper {
	if logger == nil {
		logger = slog.Default()
	}
	return &Sweeper{api: api, now: time.Now, logger: logger, ticker: func(d time.Duration) (<-chan time.Time, func()) {
		t := time.NewTicker(d)
		return t.C, t.Stop
	}}
}

// Run makes one pass at once, then one per sweepInterval, until ctx ends.
func (s *Sweeper) Run(ctx context.Context) {
	ticks, stop := s.ticker(sweepInterval)
	defer stop()
	for ctx.Err() == nil {
		s.pass(ctx)
		select {
		case <-ctx.Done():
		case <-ticks:
		}
	}
}

// pass lists once and deletes what sweepPlan chooses. A list error deletes nothing; a failed delete is
// logged and the pass goes on. A panic is recovered so the sweep cannot take the request path down.
func (s *Sweeper) pass(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("orchestration sweep panicked", "func", "pass", "panic", r)
		}
	}()
	parent := ctx
	ctx, cancel := context.WithTimeout(parent, sweepPassTimeout)
	defer cancel()
	agents, err := s.api.list(ctx)
	if err != nil {
		s.fail(parent, "list", "", err)
		return
	}
	now := s.now()
	for _, r := range sweepPlan(now, agents) {
		if err := s.api.remove(ctx, r.Agent.Name, r.Agent.UID); err != nil {
			s.fail(parent, "delete", r.Agent.Name, err)
			continue
		}
		s.logger.Info("orchestration sweep removed a per-request agent", "func", "pass",
			"agent", r.Agent.Name, "rule", r.Rule, "age", now.Sub(r.Agent.Created).Round(time.Second))
	}
}

// fail logs a failed call, unless the sweep itself is being stopped. The error is one of the client's fixed
// errors: no server text reaches it.
func (s *Sweeper) fail(ctx context.Context, step, name string, err error) {
	if ctx.Err() != nil {
		return
	}
	class, status := causeOf(err)
	s.logger.Error("orchestration sweep call failed", "func", "pass", "step", step, "agent", name,
		"class", class, "status", status, "error", err)
}
