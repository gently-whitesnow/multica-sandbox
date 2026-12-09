package service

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

func handoverAttempt() instance.Attempt {
	return instance.Attempt{TaskID: "10000000-0000-4000-8000-000000000001", RuntimeID: "10000000-0000-4000-8000-000000000002", DispatchedAt: time.Now().UTC()}
}

func TestClaimTurnWaitsForStartButNotForExecution(t *testing.T) {
	dir := t.TempDir()
	j, err := instance.OpenJournal(filepath.Join(dir, "blue"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.Close)
	path := filepath.Join(dir, "claims.lock")
	blue, green := claimTurn{path: path, journal: j}, claimTurn{path: path}
	t.Cleanup(blue.release)
	t.Cleanup(green.release)
	wantTurn := func(turn *claimTurn, want bool) {
		t.Helper()
		if ok, err := turn.acquire(); err != nil || ok != want {
			t.Fatalf("acquire = %v, %v; want %v", ok, err, want)
		}
	}
	wantTurn(&blue, true)
	wantTurn(&green, false)
	a := handoverAttempt()
	if err := j.Remember(a); err != nil {
		t.Fatal(err)
	}
	if err := j.MarkStarting(a); err != nil {
		t.Fatal(err)
	}
	if err := blue.releaseWhenSettled(); err != nil {
		t.Fatal(err)
	}
	wantTurn(&green, false)
	if err := j.MarkStarted(a); err != nil {
		t.Fatal(err)
	}
	if err := blue.releaseWhenSettled(); err != nil {
		t.Fatal(err)
	}
	wantTurn(&green, true)
	wantTurn(&blue, false)
}

func TestFleetHandoverKeepsPredecessorRunning(t *testing.T) {
	ctx := t.Context()
	a := &fleetFake{queued: map[string]int{"r": 1}}
	blue, green := newFleet(t, a), newFleet(t, a)
	for _, f := range []*fleet{blue, green} {
		f.ready["r"] = "r"
		f.done = make(chan completion, 1)
	}
	shared := t.TempDir()
	j, err := instance.OpenJournal(filepath.Join(shared, "blue"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.Close)
	path := filepath.Join(shared, "claims.lock")
	blue.claimTurn = &claimTurn{path: path, journal: j}
	green.claimTurn = &claimTurn{path: path}
	t.Cleanup(blue.claimTurn.release)
	t.Cleanup(green.claimTurn.release)
	blueExec, blueStarted, releaseBlue := track()
	greenExec, greenStarted, releaseGreen := track()
	defer close(releaseBlue)
	defer close(releaseGreen)
	claim := func(f *fleet, exec func(context.Context, multica.Task) error) {
		t.Helper()
		if err := f.claim(ctx, exec); err != nil {
			t.Fatal(err)
		}
	}
	claim(blue, blueExec)
	eventuallyLen(t, blueStarted, 1)
	a.queued["r"]++
	claim(green, greenExec)
	if len(green.active) != 0 {
		t.Fatal("green took a task before blue drained")
	}
	blue.setDraining(true)
	if err := blue.releaseClaimTurn(); err != nil {
		t.Fatal(err)
	}
	claim(green, greenExec)
	eventuallyLen(t, greenStarted, 1)
	if len(blue.active) != 1 || len(green.active) != 1 {
		t.Fatal("both controllers must retain their own active task")
	}
}

type handoverFixture struct {
	status    string
	statusErr error
	queued    int
	failed    int
}

func (*handoverFixture) Replay(context.Context) (int, error) { return 0, nil }
func (a *handoverFixture) Pending() (multica.OutboxState, error) {
	return multica.OutboxState{Queued: a.queued}, nil
}
func (a *handoverFixture) Status(context.Context, string) (string, error) {
	return a.status, a.statusErr
}
func (a *handoverFixture) AgentFail(context.Context, string, string, string, execution.Result) error {
	a.failed++
	return nil
}

func TestHandoverRecoveryFailsOnlyConfirmedExecution(t *testing.T) {
	j, err := instance.OpenJournal(filepath.Join(t.TempDir(), "blue"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(j.Close)
	a := handoverAttempt()
	if err := j.Remember(a); err != nil {
		t.Fatal(err)
	}
	if err := j.MarkStarting(a); err != nil {
		t.Fatal(err)
	}
	api := &handoverFixture{status: "running"}
	wantRecovery := func(wantOK bool, wantFailed int) {
		t.Helper()
		ok, err := settleHandover(t.Context(), api, j)
		if (wantOK && err != nil || !wantOK && !errors.Is(err, errHandoverBlocked)) || ok != wantOK || api.failed != wantFailed {
			t.Fatalf("recovery = %v, %v; failed=%d", ok, err, api.failed)
		}
	}
	wantRecovery(false, 0)
	if err := j.MarkStarted(a); err != nil {
		t.Fatal(err)
	}
	api.queued = 1
	wantRecovery(false, 0)
	api.queued = 0
	wantRecovery(true, 1)
	wantRecovery(true, 1)
}

func TestHandoverRecoveryDiscardsMissingTask(t *testing.T) {
	api := &handoverFixture{statusErr: &multica.HTTPError{Status: 404}}
	if ok, err := settleHandoverAttempt(t.Context(), api, instance.AttemptRecord{Attempt: handoverAttempt(), State: instance.Started}); !ok || err != nil || api.failed != 0 {
		t.Fatalf("missing task recovery = %v, %v; fail calls = %d", ok, err, api.failed)
	}
}

func TestHandoverSlotKeepsActivationOnRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "role-green")
	if standby, err := readSlotRole(path, true); !standby || err != nil {
		t.Fatalf("initial standby: %v, %v", standby, err)
	}
	if err := writeSlotRole(path, false); err != nil {
		t.Fatal(err)
	}
	if standby, err := readSlotRole(path, true); standby || err != nil {
		t.Fatalf("restarted active slot: %v, %v", standby, err)
	}
}

func TestStandbyRecoversItsOwnAttemptsWithoutClaimLock(t *testing.T) {
	api := &fleetFake{}
	f := newFleet(t, api)
	f.draining = true
	path := filepath.Join(t.TempDir(), "claims.lock")
	peer := claimTurn{path: path}
	if ok, err := peer.acquire(); !ok || err != nil {
		t.Fatalf("peer claim lock: %v, %v", ok, err)
	}
	t.Cleanup(peer.release)
	f.claimTurn = &claimTurn{path: path}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var recovered bool
	f.recoverOwn = func(context.Context) (bool, error) {
		recovered = true
		cancel()
		return true, nil
	}
	if err := f.serve(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if !recovered || api.claims != 0 || f.recoverOwn != nil || f.claimTurn.unlock != nil {
		t.Fatal("standby did not settle its own journal independently of claims")
	}
}

func TestCheckHandoverAllowsMirrors(t *testing.T) {
	c := Config{
		Handover: &HandoverConfig{Dir: "/var/lib/handover", Slot: "blue"},
		OpenCode: &OpenCodeConfig{
			Sessions: &SessionsConfig{TTL: "24h", Max: 4},
			Mirrors:  &MirrorsConfig{Refresh: "15m", Wait: "2m", Timeout: "10m", TTL: "720h"},
		},
	}
	if err := c.checkHandover(); err != nil {
		t.Fatalf("checkHandover with mirrors = %v; want nil", err)
	}
}
