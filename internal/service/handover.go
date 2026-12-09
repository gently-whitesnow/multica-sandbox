package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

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
}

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
	if err != nil || reports.Queued != 0 || reports.Quarantined != 0 {
		return false, err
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
	if err != nil {
		return false, err
	}
	switch status {
	case "completed", "failed", "cancelled":
		return true, nil
	case "running":
		if record.State != instance.Started {
			return false, nil // An ambiguous Start cannot justify an unfenced failure.
		}
		err := api.AgentFail(ctx, record.TaskID, "Sandbox execution stopped during handover", "runtime_recovery", execution.Result{})
		if errors.Is(err, multica.ErrDeferred) {
			return false, nil
		}
		return err == nil, err
	default:
		return false, nil
	}
}

// peerRecovery runs only under the claim lock. Holding the peer's journal lock
// until cleanup and settlement finish prevents that slot from starting again.
func peerRecovery(ctx context.Context, c Config, api *multica.Client) (bool, error) {
	h := *c.Handover
	peer := "blue"
	if h.Slot == peer {
		peer = "green"
	}
	j, err := instance.OpenJournal(filepath.Join(h.Dir, "attempts-"+peer))
	if errors.Is(err, instance.ErrInUse) {
		return true, nil // The predecessor is still running its own attempts.
	}
	if err != nil {
		return false, err
	}
	defer j.Close()
	records, err := j.Pending()
	if err != nil || len(records) == 0 {
		return err == nil, err
	}
	backend := docker.Backend{Owner: handoverOwner(c.Daemon, peer)}
	if err = backend.Reconcile(ctx); err != nil {
		return false, err
	}
	client := *api
	if err = client.UseOutbox(handoverOutbox(h, peer)); err != nil {
		return false, err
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
	if c.Kubernetes != nil || c.OpenCode == nil || c.OpenCode.Sessions == nil || c.OpenCode.Mirrors != nil {
		return fmt.Errorf("experimental handover requires Docker/OpenCode with sessions and without mirrors")
	}
	return nil
}

func openHandover(h HandoverConfig, scope identity) (*handoverState, error) {
	if err := os.MkdirAll(h.Dir, 0700); err != nil {
		return nil, err
	}
	unlock, err := instance.Lock(filepath.Join(h.Dir, "scope.lock"))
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
	return &handoverState{journal: j, turn: &claimTurn{path: filepath.Join(h.Dir, "claims.lock"), journal: j}}, nil
}
