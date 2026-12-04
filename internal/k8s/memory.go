package k8s

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	"github.com/gently-whitesnow/multica-sandbox/internal/pool"
	v1 "k8s.io/api/core/v1"
)

const memoryTimeout = 5 * time.Second

func (r *run) PeakMemory() int64 { return r.peak.Load() }

func (r *run) execFailure(ctx context.Context, err error, failed bool) error {
	if err := r.backend.leader.Err(); err != nil {
		return err
	}
	read, cancel := context.WithTimeout(r.backend.leader, memoryTimeout)
	defer cancel()
	var killed bool
	if failed {
		pod, _ := r.ownedPod(read)
		killed = podOOM(pod)
	}
	m, pressure := r.memory(read)
	if failed {
		if m.OOMKill > 0 || killed {
			return &execution.OOMError{Killed: m.OOMKill, Peak: m.Peak, Limit: m.Max}
		}
		if stall := stallError(pressure, m, 0); stall != nil {
			return stall
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func podOOM(p *v1.Pod) bool {
	if p == nil {
		return false
	}
	for _, c := range slices.Concat(p.Status.ContainerStatuses, p.Status.InitContainerStatuses) {
		if c.Name == agentContainer || c.Name == "dockerd" {
			for _, state := range []v1.ContainerState{c.State, c.LastTerminationState} {
				if state.Terminated != nil && state.Terminated.Reason == "OOMKilled" {
					return true
				}
			}
		}
	}
	return false
}

func (r *run) memory(ctx context.Context) (pool.Memory, string) {
	var out cappedOutput
	const script = `cd /sys/fs/cgroup || exit 1
cat memory.events memory.max || exit 1
test ! -r memory.peak || cat memory.peak
printf '%s\n' '--'
test ! -r memory.pressure || cat memory.pressure`
	err := r.call(ctx, []string{"/bin/sh", "-c", script}, nil, &out, nil)
	if err != nil {
		return pool.Memory{Peak: -1, Max: -1}, ""
	}
	counts, pressure, _ := strings.Cut(string(out.bytes()), "\n--\n")
	m, err := pool.ParseMemory([]byte(counts))
	if err != nil {
		m = pool.Memory{Peak: -1, Max: -1}
	}
	if m.Peak > 0 {
		r.peak.Store(m.Peak)
	}
	return m, pressure
}

func (r *run) MemoryStall(ctx context.Context, after time.Duration) *execution.MemoryStallError {
	read, cancel := context.WithTimeout(ctx, memoryTimeout)
	defer cancel()
	m, pressure := r.memory(read)
	return stallError(pressure, m, after)
}

func stallError(pressure string, m pool.Memory, after time.Duration) *execution.MemoryStallError {
	full, err := pool.FullAvg60(pressure)
	if err != nil || !(full >= execution.StallThreshold && full <= 100) {
		return nil
	}
	return &execution.MemoryStallError{After: after, Stall: full, Limit: m.Max, Peak: m.Peak}
}
