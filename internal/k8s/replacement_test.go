package k8s

import (
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttest "k8s.io/client-go/testing"
)

func TestReconcileDeletesLateProvisionalClaim(t *testing.T) {
	f := newFixture(t)
	old := seedSession(t, f, issueWorkdir, "seed", true)
	s, err := f.createSession(t.Context(), "previous-leader", old.key, issueWorkdir, 2, true)
	late := must(t, s, err)
	deleted := observeGC(t, f, nil)

	resumeOriginal(t, f, old)
	checkOK(t, f.Reconcile(t.Context()))
	if want := []string{late.name}; !reflect.DeepEqual(*deleted, want) {
		t.Fatalf("reconcile deleted %v, want %v", *deleted, want)
	}
	resumeOriginal(t, f, old)
}

func TestRollbackWithTerminatingCandidateResumesOriginalClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		old := seedSession(t, f, issueWorkdir, "seed", true)
		candidate := sessionName(old.key, "2")
		deleted := observeGC(t, f, func(p *v1.PersistentVolumeClaim) error {
			if p.Name != candidate || !provisional(p) {
				t.Fatalf("rollback must only delete its provisional claim: %v", p)
			}
			stamp := metav1.NewTime(f.now())
			p.DeletionTimestamp = &stamp
			return f.objects.Update(v1.SchemeGroupVersion.WithResource("persistentvolumeclaims"), p, p.Namespace)
		})
		f.beforePod = setSchedulingFailure
		_, err := f.Start(t.Context(), "fallback", issueWorkdir)
		requireTransient(t, err)
		if p := f.pvc(t.Context(), candidate); p.DeletionTimestamp == nil || !provisional(p) {
			t.Fatal("fixture must retain the terminating candidate")
		}
		if !reflect.DeepEqual(*deleted, []string{candidate}) {
			t.Fatalf("rollback deleted %v, want only %s", *deleted, candidate)
		}
		f.beforePod = nil
		resumeOriginal(t, f, old)
	})
}

func TestCollectionProtectsReferencedOrphanUntilPodGone(t *testing.T) {
	f := newFixture(t)
	old := seedSession(t, f, issueWorkdir, "seed", true)
	s, err := f.createSession(t.Context(), "previous-leader", old.key, issueWorkdir, 2, true)
	late := must(t, s, err)
	pods := f.core.Pods(f.config.Namespace)
	pod := podWithWorkdir(f, "lingering", late.name)
	_, err = pods.Create(t.Context(), pod, metav1.CreateOptions{})
	checkOK(t, err)
	deleted := observeGC(t, f, nil)
	cfg := Retention{TTL: 72 * time.Hour, Max: 12}
	checkOK(t, f.Reconcile(t.Context()))
	if p := f.pvc(t.Context(), late.name); !provisional(p) || p.Annotations[activeKey] != "" {
		t.Fatalf("referenced PVC must remain provisional with no reservation: %v", p.Annotations)
	}
	stale := run{backend: f.Backend, session: late, name: "previous-leader"}
	if err := stale.recordReady(t.Context(), true); err == nil {
		t.Fatal("a previous attempt promoted an abandoned candidate")
	}
	checkOK(t, f.Collect(t.Context(), cfg))
	if len(*deleted) != 0 {
		t.Fatalf("collector deleted referenced PVCs: %v", *deleted)
	}
	resumeOriginal(t, f, old)
	checkOK(t, pods.Delete(t.Context(), pod.Name, metav1.DeleteOptions{}))
	checkOK(t, f.Collect(t.Context(), cfg))
	if want := []string{late.name}; !reflect.DeepEqual(*deleted, want) {
		t.Fatalf("collector deleted %v, want %v", *deleted, want)
	}
}

func TestReconcileRetiresPredecessorAfterCandidatePromotion(t *testing.T) {
	f := newFixture(t)
	s, err := f.acquire(t.Context(), "previous", issueWorkdir)
	old := must(t, s, err)
	checkOK(t, f.release(t.Context(), old, "previous", "candidate"))
	s, err = f.createSession(t.Context(), "candidate", old.key, issueWorkdir, 2, true)
	candidate := must(t, s, err)
	r := run{backend: f.Backend, name: "candidate", nodeName: "new-node", session: candidate}
	checkOK(t, r.recordReady(t.Context(), true))
	checkOK(t, f.Reconcile(t.Context()))
	assertSuperseded(t, f, old)
	resumeOriginal(t, f, candidate)
}

func TestReconcileRetriesLatePromotionConflict(t *testing.T) {
	f := newFixture(t)
	s, err := f.acquire(t.Context(), "previous", issueWorkdir)
	old := must(t, s, err)
	checkOK(t, f.release(t.Context(), old, "previous", "candidate"))
	s, err = f.createSession(t.Context(), "candidate", old.key, issueWorkdir, 2, true)
	candidate := must(t, s, err)

	deleted := observeGC(t, f, func(p *v1.PersistentVolumeClaim) error {
		if p.Name != candidate.name || !provisional(p) || p.Annotations[activeKey] != "candidate" {
			t.Fatalf("unexpected candidate deletion: %v", p)
		}
		// The previous leader's confirmation arrives after List, just
		// before the API server checks the DELETE preconditions.
		delete(p.Annotations, provisionalKey)
		p.Annotations[lastNodeKey] = "new-node"
		return conflictAfterClaimUpdate(t, f, p)
	})
	checkOK(t, f.Reconcile(t.Context()))
	if want := []string{candidate.name}; !reflect.DeepEqual(*deleted, want) {
		t.Fatalf("Reconcile attempted deletes %v, want %v", *deleted, want)
	}
	assertSuperseded(t, f, old)
	if p := f.pvc(t.Context(), candidate.name); p.Annotations[activeKey] != "" || provisional(p) {
		t.Fatalf("candidate still reserved after reconciliation: %v", p.Annotations)
	}
	resumeOriginal(t, f, candidate)
}

func TestReconcileRetriesLatePromotionOfReferencedCandidate(t *testing.T) {
	f := newFixture(t)
	s, err := f.acquire(t.Context(), "previous", issueWorkdir)
	old := must(t, s, err)
	checkOK(t, f.release(t.Context(), old, "previous", "candidate"))
	s, err = f.createSession(t.Context(), "candidate", old.key, issueWorkdir, 2, true)
	candidate := must(t, s, err)
	pods := f.core.Pods(f.config.Namespace)
	pod := podWithWorkdir(f, "terminating", candidate.name)
	stamp := metav1.NewTime(f.now())
	pod.DeletionTimestamp = &stamp
	_, err = pods.Create(t.Context(), pod, metav1.CreateOptions{})
	checkOK(t, err)

	deleted := observeGC(t, f, nil)
	conflicted := false
	f.coreFake.PrependReactor("update", "persistentvolumeclaims", func(a clienttest.Action) (bool, runtime.Object, error) {
		p := a.(clienttest.UpdateAction).GetObject().(*v1.PersistentVolumeClaim)
		if p.Name != candidate.name || conflicted {
			return false, nil, nil
		}
		obj, err := f.objects.Get(a.GetResource(), a.GetNamespace(), candidate.name)
		current := must(t, obj, err).(*v1.PersistentVolumeClaim)
		if p.ResourceVersion != current.ResourceVersion || !provisional(p) || p.Annotations[activeKey] != "" {
			t.Fatalf("unexpected update of the referenced candidate: %v", p)
		}
		delete(current.Annotations, provisionalKey)
		conflicted = true
		return true, nil, conflictAfterClaimUpdate(t, f, current)
	})

	checkOK(t, f.Reconcile(t.Context()))
	if !conflicted || len(*deleted) != 0 {
		t.Fatalf("wanted an update conflict without any PVC deletion, got conflict=%t, deletes=%v", conflicted, *deleted)
	}
	assertSuperseded(t, f, old)
	if p := f.pvc(t.Context(), candidate.name); p.Annotations[activeKey] != "" || provisional(p) {
		t.Fatalf("confirmed PVC still reserved after reconciliation: %v", p.Annotations)
	}
	// The Pod's disappearance permits reuse of the now unreserved claim.
	checkOK(t, pods.Delete(t.Context(), pod.Name, metav1.DeleteOptions{}))
	resumeOriginal(t, f, candidate)
}

func TestReconcileRetriesReservationUpdateConflict(t *testing.T) {
	f := newFixture(t)
	s, err := f.acquire(t.Context(), "previous", issueWorkdir)
	old := must(t, s, err)
	conflicted := false
	f.coreFake.PrependReactor("update", "persistentvolumeclaims", func(a clienttest.Action) (bool, runtime.Object, error) {
		if conflicted {
			return false, nil, nil
		}
		p, err := f.objects.Get(a.GetResource(), a.GetNamespace(), old.name)
		current := must(t, p, err).(*v1.PersistentVolumeClaim)
		current.Annotations[lastNodeKey] = "late-update"
		conflicted = true
		return true, nil, conflictAfterClaimUpdate(t, f, current)
	})
	checkOK(t, f.Reconcile(t.Context()))
	if p := f.pvc(t.Context(), old.name); !conflicted || p.Annotations[activeKey] != "" || p.Annotations[lastNodeKey] != "late-update" {
		t.Fatalf("Reconcile did not clear the reservation at its latest version: %v", p.Annotations)
	}
	resumeOriginal(t, f, old)
}

func conflictAfterClaimUpdate(t *testing.T, f *fixture, p *v1.PersistentVolumeClaim) error {
	t.Helper()
	p.ResourceVersion = f.nextVersion()
	resource := v1.SchemeGroupVersion.WithResource("persistentvolumeclaims")
	checkOK(t, f.objects.Update(resource, p, p.Namespace))
	return apierrors.NewConflict(resource.GroupResource(), p.Name, errors.New("PVC updated by previous leader"))
}

func resumeOriginal(t *testing.T, f *fixture, s session) {
	t.Helper()
	started, err := f.Start(t.Context(), "resume", issueWorkdir)
	r := must(t, started, err)
	if id, reused := r.Workdir(); id != s.workdir || !reused {
		t.Fatalf("resume picked %q, reused=%t, want %q", id, reused, s.workdir)
	}
	checkOK(t, r.Remove(t.Context()))
}
