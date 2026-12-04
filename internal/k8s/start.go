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
	for fallback := false; ; fallback = true {
		r := &run{backend: b, name: "mc-attempt-" + digest(b.config.Owner, attempt, uuid.NewString())}
		r.session, err = b.acquire(ctx, r.name, w)
		if errors.Is(err, errSessionBusy) || errors.Is(err, errSessionDeleting) {
			return nil, execution.Transient(err)
		}
		if err != nil {
			return nil, err
		}
		err = r.start(ctx, template, shutdown)
		if err == nil {
			return r, nil
		}
		// A failed create without a UID may have reached the API server. Reconcile
		// removes ambiguous resources and releases their reservations on restart.
		var uncertain *uncertainCreate
		if errors.As(err, &uncertain) || b.leader.Err() != nil {
			return nil, err
		}
		var deadline *startupDeadline
		replace := !fallback && ctx.Err() == nil && r.session.reused && r.session.bound &&
			errors.As(err, &deadline) && deadline.storage
		if cleanup := r.remove(b.leader, replace); cleanup != nil {
			return nil, errors.Join(err, cleanup)
		}
		if !replace {
			return nil, execution.Transient(err)
		}
	}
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

func (r *run) Remove(ctx context.Context) error { return r.remove(ctx, false) }

func (r *run) remove(parent context.Context, supersede bool) error {
	b := r.backend
	// The attempt deadline may have expired. Cleanup is still restricted to the
	// current leader, and the next leader can recover any abandoned resources.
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
	return b.release(ctx, r.session, r.name, supersede)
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
