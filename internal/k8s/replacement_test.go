package k8s

import (
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func resumeOriginal(t *testing.T, f *fixture, s session) {
	t.Helper()
	started, err := f.Start(t.Context(), "resume", issueWorkdir)
	r := must(t, started, err)
	if id, reused := r.Workdir(); id != s.workdir || !reused {
		t.Fatalf("resume picked %q, reused=%t, want %q", id, reused, s.workdir)
	}
	checkOK(t, r.Remove(t.Context()))
}
