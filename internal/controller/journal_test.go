package controller

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	"github.com/gently-whitesnow/multica-sandbox/internal/instance"
	"github.com/gently-whitesnow/multica-sandbox/internal/multica"
)

type journalAPI struct {
	lifecycleAPI
	beforeStart func()
}

func (a journalAPI) Start(ctx context.Context, task multica.Task) error {
	a.beforeStart()
	return a.lifecycleAPI.Start(ctx, task)
}

func TestExecutionJournalTracksStartAndSettlement(t *testing.T) {
	for _, tc := range []struct {
		name string
		errs map[string]error
		want instance.AttemptState
	}{
		{name: "delivered"},
		{name: "deferred", errs: map[string]error{"complete": multica.ErrDeferred}, want: instance.Started},
		{name: "ambiguous start", errs: map[string]error{"start": errors.New("response lost")}, want: instance.Starting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, err := instance.OpenJournal(filepath.Join(t.TempDir(), "attempts"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(j.Close)
			assertState := func(want instance.AttemptState) {
				t.Helper()
				records, err := j.Pending()
				if err != nil || (want == "" && len(records) != 0) || (want != "" && (len(records) != 1 || records[0].State != want)) {
					t.Fatalf("journal = %v, %v; want state %q", records, err, want)
				}
			}
			var events []string
			p := Probe{Journal: j, Interval: time.Second, Duration: time.Second,
				API: journalAPI{lifecycleAPI{events: &events, status: "running", errs: tc.errs}, func() { assertState(instance.Starting) }},
				Launch: func(context.Context, multica.Task) (execution.Run, error) {
					if tc.want == instance.Starting {
						t.Fatal("launched after ambiguous Start")
					}
					assertState(instance.Started)
					return &testBackend{events: &events}, nil
				},
			}
			task := multica.Task{ID: id, RuntimeID: "10000000-0000-4000-8000-000000000002", DispatchedAt: time.Now().Format(time.RFC3339Nano)}
			err = p.Execute(t.Context(), task)
			if (err != nil) != (tc.want == instance.Starting) {
				t.Fatalf("execute: %v", err)
			}
			assertState(tc.want)
		})
	}
}
