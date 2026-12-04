package k8s

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const shutdownGrace = 30 * time.Second

type run struct {
	backend    *Backend
	name       string
	nodeName   string
	uid, podID types.UID
	session    session
	peak       atomic.Int64
}

var _ execution.StderrStreamer = (*run)(nil)

func (b *Backend) Start(ctx context.Context, attempt string, w execution.Workdir) (execution.ProjectedRun, error) {
	template, err := b.template(ctx)
	if err != nil {
		return nil, err
	}
	shutdown := b.now().Add(b.config.AttemptTimeout).Add(shutdownGrace)
	r := b.newRun(attempt)
	r.session, err = b.acquire(ctx, r.name, w)
	if errors.Is(err, errSessionBusy) || errors.Is(err, errSessionDeleting) {
		return nil, execution.Transient(err)
	}
	if err != nil {
		return nil, err
	}
	err = r.start(ctx, template, shutdown)
	if err == nil {
		if err := r.recordReady(ctx, false); err != nil {
			return nil, rejectedStart(err, r.Remove(b.leader))
		}
		return r, nil
	}
	if b.uncertainStart(err) {
		return nil, err
	}
	var failure *startupFailure
	if ctx.Err() == nil && r.session.reused && r.session.bound && errors.As(err, &failure) && (failure.storage || (failure.unschedulable && b.nodeUnavailable(ctx, r.session.nodeName))) {
		return r.replace(ctx, attempt, w, template, shutdown)
	}
	return nil, rejectedStart(err, r.Remove(b.leader))
}

func (b *Backend) newRun(attempt string) *run {
	return &run{backend: b, name: "mc-attempt-" + digest(b.config.Owner, attempt, uuid.NewString())}
}

// Ambiguous creates can still take effect. Reconcile removes their resources
// and resolves any outstanding workdir replacement when a leader starts.
func (b *Backend) uncertainStart(err error) bool {
	var uncertain *uncertainCreate
	return b.leader.Err() != nil || errors.As(err, &uncertain)
}

func rejectedStart(err, cleanup error) error {
	if cleanup != nil {
		var rejected *execution.RejectedError
		if errors.As(err, &rejected) {
			err = rejected.Err
		}
		return errors.Join(err, cleanup)
	}
	return execution.Transient(err)
}

type uncertainCreate struct{ error }

func (r *run) start(ctx context.Context, t blueprint, shutdown time.Time) error {
	b := r.backend
	obj, err := b.sandbox(r.name, t, r.session, shutdown)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, b.config.StartupTimeout)
	defer cancel()
	if r.session.reused {
		if err := r.waitWorkdir(ctx); err != nil {
			return err
		}
	}
	obj, err = b.sandboxAPI().Create(ctx, obj, metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("Sandbox creation rejected: %w", err)
		}
		return &uncertainCreate{fmt.Errorf("cannot confirm Sandbox creation: %w", err)}
	}
	r.uid = obj.GetUID()
	if r.uid == "" {
		return &uncertainCreate{fmt.Errorf("Sandbox returned without UID")}
	}
	return r.waitReady(ctx)
}

func (r *run) Wait(ctx context.Context) error {
	return r.waitPodExit(ctx)
}

func (r *run) Result() execution.Result { return execution.Result{Disposable: r.session.name == ""} }

func (r *run) Workdir() (string, bool) { return r.session.workdir, r.session.reused }

func (r *run) Remove(ctx context.Context) error {
	return r.teardown(ctx, func(ctx context.Context) error {
		return r.backend.release(ctx, r.session, r.name, "")
	})
}

func (r *run) teardown(parent context.Context, cleanup func(context.Context) error) error {
	b := r.backend
	// Cleanup can outlive the attempt deadline while the Lease is held.
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	stop := context.AfterFunc(b.leader, cancel)
	defer stop()
	if err := b.leader.Err(); err != nil {
		return err
	}
	if err := b.deleteSandbox(ctx, r.name, r.uid); err != nil {
		return err
	}
	return cleanup(ctx)
}

func (b *Backend) deleteSandbox(ctx context.Context, name string, uid types.UID) error {
	if uid == "" {
		return nil
	}
	background := metav1.DeletePropagationBackground
	err := b.sandboxAPI().Delete(ctx, name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid}, PropagationPolicy: &background,
	})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}
