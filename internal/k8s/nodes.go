package k8s

import (
	"context"
	"fmt"
	"slices"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
)

// Check only the node associated with the bound claim. A missing node name
// or an inconclusive lookup cannot confirm loss.
func (b *Backend) nodeUnavailable(ctx context.Context, name string) bool {
	if name == "" {
		return false
	}
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	node, err := b.core.Nodes().Get(read, name, metav1.GetOptions{})
	if err != nil {
		return apierrors.IsNotFound(err)
	}
	return slices.ContainsFunc(node.Status.Conditions, func(c v1.NodeCondition) bool {
		return c.Type == v1.NodeReady && c.Status != v1.ConditionTrue
	}) || slices.ContainsFunc(node.Spec.Taints, func(t v1.Taint) bool {
		return t.Key == v1.TaintNodeUnreachable || t.Key == v1.TaintNodeNotReady || t.Key == v1.TaintNodeOutOfService
	})
}

// Record the ready Pod's node and, for a candidate, commit its generation
// before the previous PVC can be retired.
func (r *run) recordReady(ctx context.Context, promote bool) error {
	if r.session.name == "" || (r.nodeName == "" && !promote) {
		return nil
	}
	b := r.backend
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		p, err := b.pvcs().Get(ctx, r.session.name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if p.UID != r.session.uid || !b.ownsClaim(p) || p.DeletionTimestamp != nil ||
			p.Annotations[activeKey] != r.name || provisional(p) != promote {
			return fmt.Errorf("session PVC changed before recording readiness")
		}
		if r.nodeName != "" {
			p.Annotations[lastNodeKey] = r.nodeName
		}
		if promote {
			delete(p.Annotations, provisionalKey)
		}
		_, err = b.pvcs().Update(ctx, p, metav1.UpdateOptions{})
		return err
	})
}
