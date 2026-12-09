//go:build upstream

package integration

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	"github.com/gently-whitesnow/multica-sandbox/internal/multica"
)

func singleHostHandoverContract(t *testing.T, blue *multica.Client, rt multica.Runtime) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	green, err := multica.New(os.Getenv("MULTICA_TEST_URL"), token(t))
	if err != nil {
		t.Fatal(err)
	}
	claim := func(api *multica.Client, id string) multica.Task {
		t.Helper()
		tasks, err := api.ClaimBatch(ctx, daemon, map[string]string{rt.ID: workspace}, 1)
		if err != nil || len(tasks) != 1 || tasks[0].ID != id {
			t.Fatalf("expected claim %s, got %d claims: %v", id, len(tasks), err)
		}
		return tasks[0]
	}
	long := claim(blue, enqueue(t, rt, 81))
	if err := blue.Start(ctx, long); err != nil {
		t.Fatal(err)
	}
	const session, workdir = "ses_handoverfixture", "fixture-handover-volume"
	if err := blue.ReportSession(ctx, long.ID, session, workdir); err != nil {
		t.Fatal(err)
	}
	// This claim never calls Start: the controller could have lost the response.
	lost := claim(blue, enqueue(t, rt, 82))
	// Advance only the disposable fixture's dispatch timestamps past the reclaim window.
	sql(t, fmt.Sprintf("UPDATE agent_task_queue SET dispatched_at=now()-interval '10 minutes', prepare_lease_expires_at=now()-interval '1 minute' WHERE id='%s';", lost.ID))
	same, err := green.Register(ctx, workspace, daemon)
	if err != nil || same.ID != rt.ID {
		t.Fatalf("runtime changed on handover: %q, %v", same.ID, err)
	}
	for _, slot := range []*multica.Client{blue, green} {
		if err := slot.Heartbeat(ctx, rt.ID); err != nil {
			t.Fatal(err)
		}
	}
	reclaimed := claim(green, lost.ID)
	if reclaimed.DispatchedAt == lost.DispatchedAt || !multica.Conflict(blue.Start(ctx, lost)) {
		t.Fatal("original dispatch was not fenced after reclaim")
	}
	if err := green.Start(ctx, reclaimed); err != nil {
		t.Fatal(err)
	}
	status(t, green, long.ID, "running")
	if err := blue.AgentComplete(ctx, long.ID, execution.Result{Output: "Finished on blue", SessionID: session, WorkDir: workdir}); err != nil {
		t.Fatal(err)
	}
	status(t, blue, long.ID, "completed")
	status(t, green, reclaimed.ID, "running")

	// Recover just one known-lost execution using the existing per-task callback.
	crashed := claim(blue, enqueue(t, rt, 83))
	sql(t, fmt.Sprintf("UPDATE agent_task_queue SET max_attempts=2 WHERE id='%s';", crashed.ID))
	if err := blue.Start(ctx, crashed); err != nil {
		t.Fatal(err)
	}
	if err := green.AgentFail(ctx, crashed.ID, "Fixture: execution stopped", "runtime_recovery", execution.Result{}); err != nil {
		t.Fatal(err)
	}
	status(t, green, crashed.ID, "failed")
	status(t, green, reclaimed.ID, "running")
	retryID := sql(t, fmt.Sprintf("SELECT id FROM agent_task_queue WHERE parent_task_id='%s';", crashed.ID))
	retry := claim(green, retryID)
	if retry.ParentTaskID != crashed.ID || retry.ID == crashed.ID {
		t.Fatal("recovery did not make a new attempt")
	}
	if err := green.Start(ctx, retry); err != nil {
		t.Fatal(err)
	}

	const followup = "20000000-0000-4000-8000-000000000084"
	sql(t, fmt.Sprintf(`INSERT INTO agent_task_queue(id,agent_id,runtime_id,issue_id,status,max_attempts,originator_user_id,accountable_user_id)
 SELECT '%s',agent_id,runtime_id,issue_id,'queued',1,originator_user_id,accountable_user_id FROM agent_task_queue WHERE id='%s';`, followup, long.ID))
	next := claim(green, followup)
	if next.PriorSessionID != session || next.PriorWorkDir != workdir {
		t.Fatalf("follow-up did not receive session and workdir: %q %q", next.PriorSessionID, next.PriorWorkDir)
	}
	if err := green.Start(ctx, next); err != nil {
		t.Fatal(err)
	}
	for _, task := range []multica.Task{reclaimed, retry, next} {
		if err := green.AgentComplete(ctx, task.ID, execution.Result{Output: "Fixture completed"}); err != nil {
			t.Fatal(err)
		}
	}
}
