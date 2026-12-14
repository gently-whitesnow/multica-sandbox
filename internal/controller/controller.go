package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	"github.com/gently-whitesnow/multica-sandbox/internal/instance"

	"github.com/gently-whitesnow/multica-sandbox/internal/multica"
)

type API interface {
	Register(context.Context, string, string) (multica.Runtime, error)
	Recover(context.Context, string) (multica.Recovery, error)
	Heartbeat(context.Context, string) error
	Claim(context.Context, string) (*multica.Task, error)
	RenewPreparation(context.Context, multica.Task) error
	Start(context.Context, multica.Task) error
	Status(context.Context, string) (string, error)
	Message(context.Context, string) error
	Complete(context.Context, string, execution.Result) error
	Fail(context.Context, string, error, execution.Result) error
	CancelAck(context.Context, string) error
}

type Probe struct {
	API      API
	Backend  execution.Backend
	Interval time.Duration
	Duration time.Duration
	Fail     bool
	Observe  func(string, string)
	// Finished, when set, receives every attempt whose terminal report Multica accepted
	// or queued.
	Finished func(Finish)
	Started  func(multica.Task, time.Time)
	Launch   func(context.Context, multica.Task) (execution.Run, error)
	// StartTask optionally negotiates runtime capabilities on the fenced Start.
	StartTask func(context.Context, multica.Task) (bool, error)
	Journal   *instance.Journal
}

// Finish is a reported attempt: Failure is nil on completion; Started is zero when the
// task was rejected before its workload ran.
type Finish struct {
	Task                    multica.Task
	Failure                 error
	Result                  execution.Result
	Claimed, Started, Ended time.Time
	Deferred                bool
}

func (p *Probe) Connect(ctx context.Context, workspace, daemon string) (multica.Runtime, multica.Recovery, error) {
	if p.Backend != nil {
		if err := p.Backend.Reconcile(ctx); err != nil {
			return multica.Runtime{}, multica.Recovery{}, err
		}
	}
	rt, err := p.API.Register(ctx, workspace, daemon)
	if err != nil {
		return rt, multica.Recovery{}, err
	}
	recovered, err := p.API.Recover(ctx, rt.ID)
	return rt, recovered, err
}

func (p *Probe) Run(ctx context.Context, runtime string) error {
	if p.Interval <= 0 || p.Interval > 10*time.Second || p.Duration <= 0 {
		return fmt.Errorf("interval must be in (0,10s], duration must be positive")
	}
	ticker := time.NewTicker(p.Interval)
	defer ticker.Stop()
	for {
		if err := p.heartbeat(ctx, runtime); err != nil {
			return err
		}
		task, err := p.API.Claim(ctx, runtime)
		if err != nil {
			return err
		}
		if task != nil {
			return p.execute(ctx, *task, ticker.C, true)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// execute runs a claimed task; beat heartbeats its runtime on every tick, for a runtime
// nothing else heartbeats.
func (p *Probe) execute(ctx context.Context, t multica.Task, ticks <-chan time.Time, beat bool) (result error) {
	p.observe("claimed", t.ID)
	f := Finish{Task: t, Claimed: time.Now()}
	started, err := p.start(ctx, &t)
	if err != nil || !started {
		return err
	}
	// Transcript messages are best-effort, as in the upstream daemon.
	if err := p.API.Message(ctx, t.ID); err != nil {
		p.observe("message-deferred", t.ID)
	}
	done, stop, outcome, feed, err := p.launch(ctx, t)
	if err != nil {
		var rejected *execution.RejectedError
		if errors.As(err, &rejected) {
			p.observe("rejected ("+rejected.Error()+")", t.ID)
			return p.finish(ctx, f, err, func() error { return nil }, func() execution.Result { return execution.Result{Disposable: p.Launch != nil} })
		}
		return err
	}
	defer func() {
		if cleanupErr := stop(); cleanupErr != nil {
			result = errors.Join(result, &CleanupError{Err: cleanupErr})
		}
	}()
	p.observe("started", t.ID)
	f.Started = time.Now()
	if p.Started != nil {
		p.Started(t, f.Started)
	}
	timer := time.NewTimer(p.Duration)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticks:
			if beat {
				if err := p.heartbeat(ctx, t.RuntimeID); err != nil && !multica.Transient(err) {
					return err
				}
			}
			active, err := p.reconcile(ctx, t.ID, stop, feed)
			if err != nil || !active {
				if err == nil && p.Journal != nil {
					if err = stop(); err == nil {
						err = p.forget(t)
					}
				}
				return err
			}
		case err := <-done:
			return p.finish(ctx, f, err, stop, outcome)
		case <-timer.C:
			var failure error
			if p.Backend != nil || p.Launch != nil {
				failure = &execution.TimeoutError{After: p.Duration}
			} else if p.Fail {
				failure = fmt.Errorf("probe failure requested")
			}
			return p.finish(ctx, f, failure, stop, outcome)
		}
	}
}
func (p *Probe) finish(ctx context.Context, f Finish, failure error, stop func() error, outcome func() execution.Result) error {
	id := f.Task.ID
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := stop(); err != nil {
		return err
	}
	active, err := p.reconcile(ctx, id, stop, nil)
	if err != nil || !active {
		if err == nil {
			err = p.forget(f.Task)
		}
		return err
	}
	f.Failure, f.Result, f.Ended = failure, outcome(), time.Now()
	if failure != nil {
		err = p.API.Fail(ctx, id, failure, f.Result)
	} else {
		err = p.API.Complete(ctx, id, f.Result)
	}
	switch {
	case err == nil:
		p.observe("reported", id)
		if err := p.forget(f.Task); err != nil {
			return err
		}
	case errors.Is(err, multica.ErrDeferred):
		p.observe("report-deferred", id)
		f.Deferred, err = true, nil
	default:
		return err
	}
	if p.Finished != nil {
		p.Finished(f)
	}
	return nil
}

// reconcile polls the task status and passes the answer to a running attempt's feed.
func (p *Probe) reconcile(ctx context.Context, id string, stop func() error, feed func(string, error)) (bool, error) {
	status, err := p.API.Status(ctx, id)
	if feed != nil {
		feed(status, err)
	}
	switch {
	case multica.Transient(err):
		// Keep running; the next tick or the terminal callback checks again.
		return true, nil
	case multica.Missing(err):
		p.observe("gone", id)
		return false, stop()
	case err != nil:
		return false, err
	}
	switch status {
	case "running":
		return true, nil
	case "cancelled":
		if err := stop(); err != nil {
			return false, err
		}
		err = p.API.CancelAck(ctx, id)
		if err == nil {
			p.observe("cancelled", id)
		}
		return false, err
	case "completed", "failed":
		p.observe("settled", id)
		return false, nil
	default:
		return false, fmt.Errorf("unexpected task state; execution stopped")
	}
}

// heartbeat keeps the runtime live; requests it could not answer only time out in the UI.
func (p *Probe) heartbeat(ctx context.Context, runtime string) error {
	err := p.API.Heartbeat(ctx, runtime)
	var unanswered *multica.UnansweredError
	if errors.As(err, &unanswered) {
		p.observe("runtime-request-unanswered", runtime)
		return nil
	}
	return err
}

func (p *Probe) observe(event, id string) {
	if p.Observe != nil {
		p.Observe(event, id)
	}
}
