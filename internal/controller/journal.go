package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/instance"
	"github.com/gently-whitesnow/multica-sandbox/internal/multica"
)

type UncertainStartError struct{ Err error }

func (e *UncertainStartError) Error() string {
	return fmt.Sprintf("unconfirmed Multica Start: %v", e.Err)
}
func (e *UncertainStartError) Unwrap() error { return e.Err }

func (p *Probe) start(ctx context.Context, current *multica.Task) (bool, error) {
	task := *current
	if err := p.API.RenewPreparation(ctx, task); err != nil {
		// No Start was sent. Drop the recorded claim so a drain can finish.
		return false, errors.Join(err, p.forget(task))
	}
	if err := p.PersistClaim(task); err != nil {
		return false, err
	}
	if p.Journal != nil {
		if err := p.Journal.MarkStarting(journalAttempt(task)); err != nil {
			return false, err
		}
	}
	var err error
	if p.StartTask != nil {
		current.SupplementNegotiated, err = p.StartTask(ctx, task)
	} else {
		err = p.API.Start(ctx, task)
	}
	if err != nil {
		if multica.Conflict(err) {
			p.observe("start-rejected", task.ID)
			return false, p.forget(task)
		}
		// The server may have accepted Start even when its response was lost.
		if p.Journal != nil {
			return false, &UncertainStartError{Err: err}
		}
		return false, err
	}
	if p.Journal != nil {
		if err := p.Journal.MarkStarted(journalAttempt(task)); err != nil {
			return false, &UncertainStartError{Err: err}
		}
	}
	return true, nil
}

// PersistClaim records a claim before the fleet hands it to a goroutine. It is
// idempotent when start repeats the write before calling Multica.
func (p *Probe) PersistClaim(task multica.Task) error {
	if p.Journal == nil {
		return nil
	}
	return p.Journal.Remember(journalAttempt(task))
}

func (p *Probe) forget(task multica.Task) error {
	if p.Journal == nil {
		return nil
	}
	return p.Journal.Forget(journalAttempt(task))
}

func journalAttempt(task multica.Task) instance.Attempt {
	// An invalid timestamp becomes a zero time and is refused by the journal.
	dispatched, _ := time.Parse(time.RFC3339Nano, task.DispatchedAt)
	return instance.Attempt{TaskID: task.ID, RuntimeID: task.RuntimeID, DispatchedAt: dispatched}
}
