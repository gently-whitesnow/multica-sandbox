package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	guuid "github.com/google/uuid"

	"github.com/gently-whitesnow/multica-sandbox/internal/docker"
	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	"github.com/gently-whitesnow/multica-sandbox/internal/instance"
	"github.com/gently-whitesnow/multica-sandbox/internal/multica"
)

type handoverState struct {
	journal      *instance.Journal
	turn         *claimTurn
	recoverSlots func(context.Context) (bool, error)
	recoverOwn   func(context.Context) (bool, error)
	rolePath     string
}

type slotRecovery struct {
	epoch             string
	cleaned, replayed bool
}

var errHandoverBlocked = errors.New("handover recovery is waiting")

func handoverOutbox(h HandoverConfig, slot string) string {
	return filepath.Join(h.Dir, "reports-"+slot)
}

type handoverAPI interface {
	Replay(context.Context) (int, error)
	Pending() (multica.OutboxState, error)
	Status(context.Context, string) (string, error)
	AgentFail(context.Context, string, string, string, execution.Result) error
}

func settleHandover(ctx context.Context, api handoverAPI, journal *instance.Journal) (bool, error) {
	if _, err := api.Replay(ctx); err != nil {
		return false, err
	}
	reports, err := api.Pending()
	if err != nil {
		return false, err
	}
	if reports.Queued != 0 || reports.Quarantined != 0 {
		return false, fmt.Errorf("%w: terminal reports queued=%d quarantined=%d", errHandoverBlocked, reports.Queued, reports.Quarantined)
	}
	records, err := journal.Pending()
	if err != nil {
		return false, err
	}
	for _, record := range records {
		ok, err := settleHandoverAttempt(ctx, api, record)
		if err != nil || !ok {
			return false, err
		}
		if err := journal.Forget(record.Attempt); err != nil {
			return false, err
		}
	}
	return true, nil
}

func settleHandoverAttempt(ctx context.Context, api handoverAPI, record instance.AttemptRecord) (bool, error) {
	if record.State == instance.Claimed {
		return true, nil // No Start was sent. Let Multica reclaim the dispatch.
	}
	status, err := api.Status(ctx, record.TaskID)
	if multica.Missing(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	switch status {
	case "completed", "failed", "cancelled":
		return true, nil
	case "running":
		if record.State != instance.Started {
			return false, fmt.Errorf("%w: ambiguous Start for task %s", errHandoverBlocked, record.TaskID)
		}
		err := api.AgentFail(ctx, record.TaskID, "Sandbox execution stopped during handover", "runtime_recovery", execution.Result{})
		if errors.Is(err, multica.ErrDeferred) {
			return false, fmt.Errorf("%w: deferred terminal report for task %s", errHandoverBlocked, record.TaskID)
		}
		return err == nil, err
	default:
		return false, fmt.Errorf("%w: unconfirmed task %s", errHandoverBlocked, record.TaskID)
	}
}

// peerRecovery runs only under the claim lock. Holding the peer's journal lock
// until cleanup and settlement finish prevents that slot from starting again.
func (r *slotRecovery) peerRecovery(ctx context.Context, c Config, api *multica.Client) (bool, error) {
	h := *c.Handover
	peer := "blue"
	if h.Slot == peer {
		peer = "green"
	}
	j, err := instance.OpenJournal(filepath.Join(h.Dir, "attempts-"+peer))
	if errors.Is(err, instance.ErrInUse) {
		*r = slotRecovery{}
		return true, nil // The predecessor is still running its own attempts.
	}
	if err != nil {
		return false, err
	}
	defer j.Close()
	epoch, err := os.ReadFile(filepath.Join(h.Dir, "epoch-"+peer))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if r.epoch != string(epoch) {
		*r = slotRecovery{epoch: string(epoch)}
	}
	if !r.cleaned {
		backend := docker.Backend{
			Owner: handoverOwner(c.Daemon, peer),
			TouchSession: func(vol string) error {
				return docker.TouchSession(filepath.Join(h.Dir, "sessions"), vol)
			},
		}
		if err = backend.Reconcile(ctx); err != nil {
			return false, err
		}
		r.cleaned = true
	}
	client := *api
	if err = client.UseOutbox(handoverOutbox(h, peer)); err != nil {
		return false, err
	}
	client.OnTerminalReplay(j.Acknowledge)
	if !r.replayed {
		r.replayed = true
		if _, err := client.ReplayNow(ctx); err != nil {
			return false, err
		}
	}
	return settleHandover(ctx, &client, j)
}

func handoverOwner(daemon, slot string) string {
	return guuid.NewSHA1(guuid.NameSpaceOID, []byte("multica-sandbox:"+daemon+":"+slot)).String()
}

func (c Config) checkHandover() error {
	h := c.Handover
	if h == nil {
		return nil
	}
	if !filepath.IsAbs(h.Dir) || filepath.Clean(h.Dir) != h.Dir || h.Dir == "/" || (h.Slot != "blue" && h.Slot != "green") {
		return fmt.Errorf("handover needs a shared absolute directory and a blue or green slot")
	}
	if c.Kubernetes != nil || c.OpenCode == nil || c.OpenCode.Sessions == nil {
		return fmt.Errorf("experimental handover requires Docker/OpenCode with sessions")
	}
	return nil
}

func openHandover(ctx context.Context, h HandoverConfig, scope identity) (*handoverState, error) {
	if err := os.MkdirAll(h.Dir, 0700); err != nil {
		return nil, err
	}
	unlock, err := waitScopeLock(ctx, filepath.Join(h.Dir, "scope.lock"))
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := bindState(h.Dir, scope); err != nil {
		return nil, err
	}
	j, err := instance.OpenJournal(filepath.Join(h.Dir, "attempts-"+h.Slot))
	if err != nil {
		return nil, err
	}
	if err := writeHandoverState(filepath.Join(h.Dir, "epoch-"+h.Slot), guuid.NewString()); err != nil {
		j.Close()
		return nil, err
	}
	return &handoverState{journal: j, rolePath: filepath.Join(h.Dir, "role-"+h.Slot), turn: &claimTurn{path: filepath.Join(h.Dir, "claims.lock"), journal: j, wake: make(chan struct{}, 1)}}, nil
}

func waitScopeLock(ctx context.Context, path string) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		unlock, err := instance.Lock(path)
		if !errors.Is(err, instance.ErrInUse) {
			return unlock, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for handover scope: %w", ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func readSlotRole(path string, initialStandby bool) (bool, error) {
	role, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return initialStandby, writeSlotRole(path, initialStandby)
	}
	if err != nil {
		return false, err
	}
	switch string(role) {
	case "active":
		return false, nil
	case "standby":
		return true, nil
	default:
		return false, errors.New("invalid persisted handover slot role")
	}
}

func writeSlotRole(path string, standby bool) error {
	role := "active"
	if standby {
		role = "standby"
	}
	return writeHandoverState(path, role)
}

func writeHandoverState(path, value string) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".handover-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.WriteString(value); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}
