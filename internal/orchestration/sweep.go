package orchestration

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"time"
)

// The pace of the sweep is fixed. The ages and the count it decides by are sweepRules, from Limits.
const (
	// sweepInterval is how often a pass runs; the first runs at start-up.
	sweepInterval = time.Minute
	// sweepPassTimeout bounds one pass (a list of up to listMaxPages pages and its deletes).
	sweepPassTimeout = 30 * time.Second
)

type sweepRules struct {
	// grace is the age before which the sweep never deletes an Agent.
	grace time.Duration
	// maxAge is the age at which any Agent goes, Ready or not.
	maxAge time.Duration
	// highWater is how many Agents remain after the pressure rule. The quota leaves room for more
	// (charts/drydock/templates/security/quota.yaml), both from Limits.MaxRuns.
	highWater int
}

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

// sweepPlan decides which Agents to delete, from the clock, the listed Agents and the rules alone. Nothing
// younger than the grace is ever chosen, and an Agent already being deleted is neither counted nor chosen.
//  1. not ready: never Ready and at least the grace old (an Agent that was Ready once may be rebuilding;
//     the other rules still apply to it);
//  2. old: at least maxAge old;
//  3. pressure: while more than highWater remain, the oldest first (name breaks a tie) among those at
//     least the grace old.
func sweepPlan(now time.Time, agents []agentState, rules sweepRules) []removal {
	var out []removal
	var kept []agentState
	for _, a := range agents {
		age := now.Sub(a.Created)
		switch {
		case a.Deleting || !isRunAgentName(a.Name):
		case !a.Ready && a.NeverReady && age >= rules.grace:
			out = append(out, removal{a, ruleNotReady})
		case age >= rules.maxAge:
			out = append(out, removal{a, ruleOld})
		default:
			kept = append(kept, a)
		}
	}
	over := len(kept) - rules.highWater
	if over <= 0 {
		return out
	}
	slices.SortFunc(kept, func(x, y agentState) int {
		return cmp.Or(x.Created.Compare(y.Created), cmp.Compare(x.Name, y.Name))
	})
	for _, a := range kept {
		if over == 0 || now.Sub(a.Created) < rules.grace {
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
	rules  sweepRules
	now    func() time.Time
	ticker func(time.Duration) (<-chan time.Time, func())
	logger *slog.Logger
}

// NewSweeper returns a Sweeper for api with the limits that New has accepted. A nil logger is slog.Default.
func NewSweeper(api *AgentAPI, limits Limits, logger *slog.Logger) *Sweeper {
	if logger == nil {
		logger = slog.Default()
	}
	return &Sweeper{api: api, rules: limits.sweepRules(), now: time.Now, logger: logger, ticker: func(d time.Duration) (<-chan time.Time, func()) {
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
	for _, r := range sweepPlan(now, agents, s.rules) {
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
