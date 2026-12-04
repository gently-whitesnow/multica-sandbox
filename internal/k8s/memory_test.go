package k8s

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	v1 "k8s.io/api/core/v1"
)

func TestMemoryFailureFromPodStatus(t *testing.T) {
	for _, name := range []string{"agent", "dockerd"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.beforePod = func(p *v1.Pod) {
				s := v1.ContainerState{Terminated: &v1.ContainerStateTerminated{Reason: "OOMKilled"}}
				if name == agentContainer {
					p.Status.ContainerStatuses[0].LastTerminationState = s
				} else {
					p.Status.InitContainerStatuses = []v1.ContainerStatus{{Name: name, State: s}}
				}
			}
			r := episodicRun(t, f)
			f.exec = memoryExec(t, "")
			err := r.Execute(t.Context(), []string{"false"})
			var oom *execution.OOMError
			if !errors.As(err, &oom) {
				t.Fatalf("%s OOM returned %v", name, err)
			}
		})
	}
}

func TestMemoryFailureFromCgroup(t *testing.T) {
	for _, tc := range []struct {
		name, kills, pressure string
	}{
		{"oom", "1", "13.00"},
		{"stall", "0", "51.00"},
		{"normal", "0", "49.99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			r := episodicRun(t, f)
			f.exec = memoryExec(t, "oom 1\noom_kill "+tc.kills+"\n1610612736\n1572864000\n--\nfull avg10=25 avg60="+tc.pressure+" avg300=1 total=400\n")
			err := r.Execute(t.Context(), []string{"false"})
			verifyMemory(t, tc.name, r, err)
		})
	}
}

func verifyMemory(t *testing.T, mode string, r *run, err error) {
	t.Helper()
	var oom *execution.OOMError
	var stall *execution.MemoryStallError
	switch mode {
	case "oom":
		if !errors.As(err, &oom) || oom.Killed != 1 || oom.Peak != 1572864000 || oom.Limit != 1610612736 {
			t.Fatalf("cgroup OOM = %v", err)
		}
	case "stall":
		if !errors.As(err, &stall) || stall.Stall != 51 || stall.Limit != 1610612736 {
			t.Fatalf("cgroup stall = %v", err)
		}
		if idle := r.MemoryStall(t.Context(), time.Minute); idle == nil || idle.After != time.Minute {
			t.Fatalf("watchdog stall = %v", idle)
		}
	default:
		if err == nil || errors.As(err, &oom) || errors.As(err, &stall) {
			t.Fatalf("ordinary command failure = %v", err)
		}
	}
	if peak := r.PeakMemory(); peak != 1572864000 {
		t.Fatalf("peak memory = %d", peak)
	}
}

func memoryExec(t *testing.T, memory string) execFunc {
	t.Helper()
	return func(_ context.Context, _ string, cmd []string, _ io.Reader, stdout, _ io.Writer) error {
		if cmd[0] == helper || memory == "" {
			return errors.New("command failed")
		}
		for _, file := range []string{"memory.events", "memory.max", "memory.peak", "memory.pressure"} {
			if !strings.Contains(cmd[2], file) {
				t.Errorf("memory exec skipped %s", file)
			}
		}
		_, err := io.WriteString(stdout, memory)
		return err
	}
}
