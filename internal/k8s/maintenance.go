package k8s

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
)

type Retention struct {
	TTL, Grace, Interval time.Duration
	Max                  int
	Closed               func(context.Context, string, []string) (map[string]time.Time, error)
}

func (b *Backend) Reconcile(ctx context.Context) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		return b.reconcileOnce(ctx)
	})
}

func (b *Backend) reconcileOnce(ctx context.Context) error {
	owned, err := b.sandboxAPI().List(ctx, matching(ownerLabel, b.config.Owner, "", ""))
	if err != nil {
		return err
	}
	for _, obj := range owned.Items {
		if obj.GetLabels()[ownerLabel] != b.config.Owner || obj.GetUID() == "" {
			return fmt.Errorf("invalid owned Sandbox identity")
		}
		if err := b.deleteSandbox(ctx, obj.GetName(), obj.GetUID()); err != nil {
			return err
		}
	}
	claims, err := b.pvcs().List(ctx, matching(ownerLabel, b.config.Owner, "", ""))
	if err != nil {
		return err
	}
	// Resolve candidates before clearing their predecessors' reservations.
	// A late promotion conflicts with cleanup and forces a fresh snapshot.
	if err := b.reconcileProvisional(ctx, claims.Items); err != nil {
		return err
	}
	for _, p := range claims.Items {
		if b.ownsClaim(&p) && !provisional(&p) && p.DeletionTimestamp == nil && p.Annotations[replacementKey] != "" {
			if err := b.reconcileReplacement(ctx, &p, claims.Items); err != nil {
				return err
			}
		}
	}
	for _, p := range claims.Items {
		if b.ownsClaim(&p) && !provisional(&p) && p.DeletionTimestamp == nil && p.Annotations[activeKey] != "" {
			if err := b.clearActive(ctx, &p); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}

func (b *Backend) reconcileProvisional(ctx context.Context, claims []v1.PersistentVolumeClaim) error {
	var live map[string]claimReferences
	for i := range claims {
		p := &claims[i]
		if !b.ownsClaim(p) || !provisional(p) || p.DeletionTimestamp != nil {
			continue
		}
		if live == nil {
			var err error
			live, err = b.liveClaims(ctx)
			if err != nil {
				return err
			}
		}
		_, referenced := live[p.Name]
		if !referenced {
			if err := b.deleteClaim(ctx, p); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		} else if p.Annotations[activeKey] != "" {
			// Keep the PVC while referenced. Clearing its reservation also
			// prevents the previous attempt from promoting it after a retry.
			if err := b.clearActive(ctx, p); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}

func (b *Backend) deleteClaim(ctx context.Context, p *v1.PersistentVolumeClaim) error {
	return b.pvcs().Delete(ctx, p.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &p.UID, ResourceVersion: &p.ResourceVersion},
	})
}

func (b *Backend) ownsClaim(p *v1.PersistentVolumeClaim) bool {
	key, gen := p.Labels[sessionLabel], p.Labels[generationLabel]
	return key != "" && gen != "" && p.Labels[ownerLabel] == b.config.Owner &&
		p.Name == sessionName(key, gen) && p.UID != "" && p.ResourceVersion != "" &&
		len(p.OwnerReferences) == 0 && p.Annotations[workdirKey] != ""
}

type claimReferences struct {
	nodeLostPod bool
	otherPod    bool
}

func (b *Backend) liveClaims(ctx context.Context) (map[string]claimReferences, error) {
	sandboxes, err := b.sandboxAPI().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	pods, err := b.core.Pods(b.config.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	live := map[string]claimReferences{}
	for _, s := range sandboxes.Items {
		volumes, _, err := unstructured.NestedSlice(s.Object, "spec", "podTemplate", "spec", "volumes")
		if err != nil {
			return nil, err
		}
		for _, item := range volumes {
			if volume, ok := item.(map[string]any); ok {
				claim, _, _ := unstructured.NestedString(volume, "persistentVolumeClaim", "claimName")
				if claim != "" {
					live[claim] = claimReferences{}
				}
			}
		}
	}
	for _, pod := range pods.Items {
		lost := pod.Status.Reason == "NodeLost" && (pod.DeletionTimestamp != nil || pod.Status.Phase == v1.PodFailed)
		for _, volume := range pod.Spec.Volumes {
			if volume.PersistentVolumeClaim != nil {
				claim := volume.PersistentVolumeClaim.ClaimName
				refs := live[claim]
				refs.nodeLostPod = refs.nodeLostPod || lost
				refs.otherPod = refs.otherPod || !lost
				live[claim] = refs
			}
		}
	}
	return live, nil
}

func (b *Backend) Sweep(ctx context.Context, cfg Retention, report func(error)) {
	tick := time.NewTicker(cfg.Interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := b.Collect(ctx, cfg); err != nil && ctx.Err() == nil {
				report(err)
			}
		}
	}
}

type idleClaim struct {
	pvc     *v1.PersistentVolumeClaim
	used    time.Time
	expired bool
}

func (b *Backend) Collect(ctx context.Context, cfg Retention) error {
	pvcs, err := b.pvcs().List(ctx, matching(ownerLabel, b.config.Owner, "", ""))
	if err != nil {
		return err
	}
	live, err := b.liveClaims(ctx)
	if err != nil {
		return err
	}
	idle, kept, err := b.collectionPlan(ctx, cfg, pvcs.Items, live)
	if err != nil {
		return err
	}
	for _, c := range idle {
		if !c.expired && kept <= cfg.Max {
			continue
		}
		err := b.deleteClaim(ctx, c.pvc)
		switch {
		case err == nil || apierrors.IsNotFound(err):
			if !c.expired {
				kept--
			}
		case apierrors.IsConflict(err):
			// A concurrent reservation or replacement protects this snapshot.
			return nil
		default:
			return err
		}
	}
	return nil
}

func (b *Backend) collectionPlan(ctx context.Context, cfg Retention, claims []v1.PersistentVolumeClaim, live map[string]claimReferences) ([]idleClaim, int, error) {
	now := b.now()
	var idle []idleClaim
	issues := map[string][]string{}
	kept := 0
	replacements := b.activeReplacements(claims)
	for i := range claims {
		p := &claims[i]
		if !b.ownsClaim(p) || p.DeletionTimestamp != nil {
			continue
		}
		kept++
		// Even a Pod on a lost node can still write to its old disk.
		if _, referenced := live[p.Name]; referenced {
			continue
		}
		a := p.Annotations
		if provisional(p) {
			if !replacements[a[activeKey]] {
				idle = append(idle, idleClaim{pvc: p, expired: true})
			}
			continue
		}
		if a[activeKey] != "" || a[replacementKey] != "" {
			continue
		}
		used, err := time.Parse(time.RFC3339Nano, a[lastUsedKey])
		if err != nil {
			return nil, 0, fmt.Errorf("invalid session PVC last_used")
		}
		if a[supersededKey] != "" && now.Sub(used) < cfg.Grace {
			// Keep the generation marker across failover while its successor starts.
			continue
		}
		idle = append(idle, idleClaim{pvc: p, used: used, expired: now.Sub(used) > cfg.TTL || a[supersededKey] != ""})
		if conversation := a[conversationKey]; conversation != "" && !strings.HasPrefix(conversation, "chat:") {
			issues[a[workspaceKey]] = append(issues[a[workspaceKey]], conversation)
		}
	}
	closed := closedSessions(ctx, cfg, issues)
	for i, c := range idle {
		a := c.pvc.Annotations
		updated := closed[a[workspaceKey]][a[conversationKey]]
		idle[i].expired = c.expired || (!updated.IsZero() && now.Sub(updated) > cfg.Grace)
		if idle[i].expired {
			kept--
		}
	}
	slices.SortFunc(idle, func(a, b idleClaim) int {
		if order := a.used.Compare(b.used); order != 0 {
			return order
		}
		return strings.Compare(a.pvc.Name, b.pvc.Name)
	})
	return idle, kept, nil
}

func (b *Backend) activeReplacements(claims []v1.PersistentVolumeClaim) map[string]bool {
	attempts := map[string]bool{}
	for i := range claims {
		p := &claims[i]
		if attempt := p.Annotations[replacementKey]; attempt != "" && b.ownsClaim(p) && p.DeletionTimestamp == nil {
			attempts[attempt] = true
		}
	}
	return attempts
}

func closedSessions(ctx context.Context, cfg Retention, issues map[string][]string) map[string]map[string]time.Time {
	closed := map[string]map[string]time.Time{}
	if cfg.Closed != nil {
		for workspace, ids := range issues {
			closed[workspace], _ = cfg.Closed(ctx, workspace, ids)
		}
	}
	return closed
}
