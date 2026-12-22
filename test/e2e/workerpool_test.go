//go:build e2e

package e2e

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// workerResources is what install/values/kagent.yaml gives the Substrate worker pool. Substrate reads the
// worker's capacity from its limits, so these numbers are the booking ceiling: CPU 4000m / 250m is 16 actors,
// memory (4096 - 64) Mi / 384 Mi is 10 (integer division of 10.5), so about 10 concurrent agents.
type workerResources struct {
	Requests map[string]string `json:"requests"`
	Limits   map[string]string `json:"limits"`
}

var wantWorkerResources = workerResources{
	Requests: map[string]string{"cpu": "500m", "memory": "1Gi"},
	Limits:   map[string]string{"cpu": "4", "memory": "4Gi"},
}

// TestWorkerPoolIsSized checks that the worker pool carries explicit requests and limits, that it runs one
// worker, and that the running worker has them. An unsized worker reports the whole node as its capacity, and two such workers would
// double-book it; it is also BestEffort, the first pod evicted under node pressure. The capacity Substrate
// reports (ateapi's ate_worker_cpu_capacity and ate_worker_memory_capacity_bytes) is not read here: it needs a
// port-forward to ateapi, and the limits it derives from are asserted instead.
func TestWorkerPoolIsSized(t *testing.T) {
	failDiag(t)

	t.Run("the WorkerPool template", func(t *testing.T) {
		raw := jsonPath(t, nsKagent, "workerpools.ate.dev/kagent-default", "{.spec.template.resources}")
		require.NotEmpty(t, raw, "the WorkerPool kagent-default must carry template.resources")
		var got workerResources
		require.NoError(t, json.Unmarshal([]byte(raw), &got), raw)
		assert.Equal(t, wantWorkerResources, got)
	})

	// One worker on purpose: a second one on the same node would add places to book, but no CPU or memory
	// behind them.
	t.Run("the WorkerPool replicas", func(t *testing.T) {
		replicas := jsonPath(t, nsKagent, "workerpools.ate.dev/kagent-default", "{.spec.replicas}")
		require.NotEmpty(t, replicas, "the replicas of the WorkerPool kagent-default could not be read")
		assert.Equal(t, "1", replicas, "the WorkerPool kagent-default must run one worker")
	})

	t.Run("the running worker pod", func(t *testing.T) {
		type podList struct {
			Items []struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Spec struct {
					Containers []struct {
						Image     string          `json:"image"`
						Resources workerResources `json:"resources"`
					} `json:"containers"`
				} `json:"spec"`
				Status struct {
					Phase    string `json:"phase"`
					QOSClass string `json:"qosClass"`
				} `json:"status"`
			} `json:"items"`
		}
		var pods podList
		eventually(t, 2*time.Minute, 5*time.Second, "a running worker pod of the pool kagent-default", func() (bool, string) {
			res := run(t, time.Minute, "kubectl", "get", "pods", "--all-namespaces", "-o", "json")
			if res.code != 0 {
				return false, res.stderr
			}
			// A fresh value on every poll: decoding into a reused one keeps fields of earlier pods.
			var got podList
			if err := json.Unmarshal([]byte(res.stdout), &got); err != nil {
				return false, err.Error()
			}
			pods = got
			for _, p := range pods.Items {
				for _, c := range p.Spec.Containers {
					if strings.Contains(c.Image, "/ateworker-") && p.Status.Phase == "Running" {
						return true, p.Metadata.Name
					}
				}
			}
			return false, "no running pod with an ateworker image"
		})
		var workers int
		for _, p := range pods.Items {
			for _, c := range p.Spec.Containers {
				if !strings.Contains(c.Image, "/ateworker-") {
					continue
				}
				workers++
				assert.Equal(t, wantWorkerResources, c.Resources, "worker pod %s", p.Metadata.Name)
				assert.Equal(t, "Burstable", p.Status.QOSClass, "worker pod %s must not be BestEffort", p.Metadata.Name)
			}
		}
		assert.Positive(t, workers, "a worker pod must exist")
	})
}
