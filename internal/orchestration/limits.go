package orchestration

import (
	"cmp"
	"fmt"
	"time"
)

// The default and range of each limit, as charts/drydock/values.schema.json has them.
const (
	defaultMaxRuns, minMaxRuns, maxMaxRuns                         = 20, 4, 200
	defaultRunStartMinutes, minRunStartMinutes, maxRunStartMinutes = 5, 1, 30
	// A message ID is valid for 24 hours and a session for 25, so no Agent needs to be older.
	defaultRunMaxAgeHours, minRunMaxAgeHours, maxRunMaxAgeHours          = 24, 1, 24
	defaultRoutingConfidence, minRoutingConfidence, maxRoutingConfidence = 0.7, 0.1, 1.0
	// A list_tasks of maxPageSize tasks needs about 26 KiB, so the least default page is well above the 4 KiB
	// floor of a caller's own max_bytes.
	defaultResultPageKiB, minResultPageKiB, maxResultPageKiB = 128, 32, maxMCPResult >> 10
	// Each row of list_runs costs one read of the controller, inside the runs read budget.
	defaultListRuns, minListRuns, maxListRuns = 20, 1, 50
	// The chart sizes the pod's memory from this: orchestration.filter.memoryLimitMiB.
	defaultMaxCalls, minMaxCalls, maxMaxCalls = 48, 4, 400
)

// Limits are the numbers an operator may change, each a chart value under orchestration. A field's zero
// value is its default.
type Limits struct {
	// MaxRuns is how many per-request Agent objects the Agent quota leaves room for (maxRuns).
	MaxRuns int
	// SnapshotUploadMinutes is how long one upload of a folder snapshot may take (snapshotUploadMinutes).
	SnapshotUploadMinutes int
	// RunStartMinutes is how long a per-request Agent may take to become Ready (runStartMinutes).
	RunStartMinutes int
	// RunMaxAgeHours is the age at which the sweep removes any per-request Agent (runMaxAgeHours).
	RunMaxAgeHours int
	// RoutingConfidence is what a decision model's choice must reach before prepare_invoke acts on it
	// (routingConfidence).
	RoutingConfidence float64
	// ResultPageKiB bounds a task result whose caller gave no max_bytes (resultPageKiB).
	ResultPageKiB int
	// ListRuns is how many runs one list_runs answer shows (listRuns).
	ListRuns int
	// MaxCalls is how many authenticated calls the filter serves at once (maxCalls).
	MaxCalls int
}

// check refuses a limit outside its range, naming the filter's variable for it.
func (l Limits) check() error {
	l = l.withDefaults()
	for _, f := range []struct {
		variable         string
		value, low, high int
	}{
		{"DRYDOCK_MAX_RUNS", l.MaxRuns, minMaxRuns, maxMaxRuns},
		{"DRYDOCK_SNAPSHOT_UPLOAD_MINUTES", l.SnapshotUploadMinutes, minSnapshotUploadMinutes, maxSnapshotUploadMinutes},
		{"DRYDOCK_RUN_START_MINUTES", l.RunStartMinutes, minRunStartMinutes, maxRunStartMinutes},
		{"DRYDOCK_RUN_MAX_AGE_HOURS", l.RunMaxAgeHours, minRunMaxAgeHours, maxRunMaxAgeHours},
		{"DRYDOCK_RESULT_PAGE_KIB", l.ResultPageKiB, minResultPageKiB, maxResultPageKiB},
		{"DRYDOCK_LIST_RUNS", l.ListRuns, minListRuns, maxListRuns},
		{"DRYDOCK_MAX_CALLS", l.MaxCalls, minMaxCalls, maxMaxCalls},
	} {
		if f.value < f.low || f.value > f.high {
			return fmt.Errorf("%s must be from %d to %d", f.variable, f.low, f.high)
		}
	}
	// Written so that NaN fails.
	if c := l.RoutingConfidence; !(c >= minRoutingConfidence && c <= maxRoutingConfidence) {
		return fmt.Errorf("DRYDOCK_ROUTING_CONFIDENCE must be from %g to %g", minRoutingConfidence, maxRoutingConfidence)
	}
	return nil
}

func (l Limits) withDefaults() Limits {
	l.MaxRuns = cmp.Or(l.MaxRuns, defaultMaxRuns)
	l.SnapshotUploadMinutes = cmp.Or(l.SnapshotUploadMinutes, defaultSnapshotUploadMinutes)
	l.RunStartMinutes = cmp.Or(l.RunStartMinutes, defaultRunStartMinutes)
	l.RunMaxAgeHours = cmp.Or(l.RunMaxAgeHours, defaultRunMaxAgeHours)
	l.RoutingConfidence = cmp.Or(l.RoutingConfidence, defaultRoutingConfidence)
	l.ResultPageKiB = cmp.Or(l.ResultPageKiB, defaultResultPageKiB)
	l.ListRuns = cmp.Or(l.ListRuns, defaultListRuns)
	l.MaxCalls = cmp.Or(l.MaxCalls, defaultMaxCalls)
	return l
}

// startDeadline is how long a created Agent may stay not Ready before a returning caller removes it.
func (l Limits) startDeadline() time.Duration {
	return time.Duration(l.withDefaults().RunStartMinutes) * time.Minute
}

// sweepRules are what the sweep decides by.
func (l Limits) sweepRules() sweepRules {
	l = l.withDefaults()
	return sweepRules{
		// One minute past the request path's deadline, so a caller who keeps asking gets workspace_failed first.
		grace:  l.startDeadline() + time.Minute,
		maxAge: time.Duration(l.RunMaxAgeHours) * time.Hour,
		// A quarter of the per-request slots, rounded up, stays free for new requests.
		highWater: l.MaxRuns - (l.MaxRuns+3)/4,
	}
}
