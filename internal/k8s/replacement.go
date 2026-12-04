package k8s

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
)

func (r *run) replace(ctx context.Context, attempt string, w execution.Workdir, template blueprint, shutdown time.Time) (execution.ProjectedRun, error) {
	b := r.backend
	next := b.newRun(attempt)
	if err := r.teardown(b.leader, func(ctx context.Context) error {
		return b.release(ctx, r.session, r.name, next.name)
	}); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, next.rollbackReplacement(r.session, err)
	}
	var err error
	next.session, err = b.createSession(ctx, next.name, r.session.key, w, r.session.nextGeneration, true)
	if err != nil {
		var rejected *execution.RejectedError
		if !errors.Is(err, errSessionBusy) && !errors.As(err, &rejected) {
			// A lost Create response may still leave a candidate for Reconcile.
			return nil, err
		}
		return nil, next.rollbackReplacement(r.session, err)
	}

	if err := next.start(ctx, template, shutdown); err != nil {
		if b.uncertainStart(err) {
			return nil, err
		}
		return nil, next.rollbackReplacement(r.session, err)
	}
	if err := next.recordReady(ctx, true); err != nil {
		return nil, err
	}
	if err := b.finishReplacement(ctx, r.session, next.name, true); err != nil {
		return nil, err
	}
	return next, nil
}

func (r *run) rollbackReplacement(old session, cause error) error {
	err := r.teardown(r.backend.leader, func(ctx context.Context) error {
		if err := r.backend.discardCandidate(ctx, r.session, r.name); err != nil {
			return err
		}
		return r.backend.finishReplacement(ctx, old, r.name, false)
	})
	return rejectedStart(cause, err)
}

// The old PVC holds the replacement reservation until the candidate is ready
// or its deletion is accepted. This update commits or aborts the transition.
func (b *Backend) finishReplacement(ctx context.Context, old session, attempt string, promote bool) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		p, err := b.pvcs().Get(ctx, old.name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if p.UID != old.uid || !b.ownsClaim(p) || p.DeletionTimestamp != nil ||
			p.Annotations[replacementKey] != attempt || p.Annotations[activeKey] != "" {
			return fmt.Errorf("session PVC changed during replacement")
		}
		return b.updateReplacement(ctx, p, promote)
	})
}

func (b *Backend) updateReplacement(ctx context.Context, p *v1.PersistentVolumeClaim, promote bool) error {
	delete(p.Annotations, replacementKey)
	if promote {
		p.Annotations[supersededKey] = b.stamp()
		p.Annotations[lastUsedKey] = p.Annotations[supersededKey]
	}
	_, err := b.pvcs().Update(ctx, p, metav1.UpdateOptions{})
	return err
}

func (b *Backend) discardCandidate(ctx context.Context, s session, attempt string) error {
	if s.name == "" {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		p, err := b.pvcs().Get(ctx, s.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if p.UID != s.uid || !b.ownsClaim(p) || p.Annotations[activeKey] != attempt || !provisional(p) {
			return fmt.Errorf("candidate PVC changed before deletion")
		}
		err = b.deleteClaim(ctx, p)
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	})
}

// A reservation may outlive candidate promotion if the leader stopped before
// retiring its predecessor. Finish that commit before clearing active attempts.
func (b *Backend) reconcileReplacement(ctx context.Context, old *v1.PersistentVolumeClaim, claims []v1.PersistentVolumeClaim) error {
	if old.Annotations[activeKey] != "" {
		return fmt.Errorf("session PVC has an active attempt during replacement")
	}
	attempt := old.Annotations[replacementKey]
	for i := range claims {
		p := &claims[i]
		if p.UID != old.UID && p.Labels[sessionLabel] == old.Labels[sessionLabel] &&
			p.Annotations[activeKey] == attempt && b.ownsClaim(p) && !provisional(p) && p.DeletionTimestamp == nil {
			return b.updateReplacement(ctx, old, true)
		}
	}
	return b.updateReplacement(ctx, old, false)
}
