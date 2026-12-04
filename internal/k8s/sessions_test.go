package k8s

import (
	"errors"
	"testing"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttest "k8s.io/client-go/testing"
)

func seedSession(t *testing.T, f *fixture, w execution.Workdir, holder string, bound bool) session {
	t.Helper()
	s, err := f.acquire(t.Context(), holder, w)
	s = must(t, s, err)
	if bound {
		p := f.pvc(t.Context(), s.name)
		p.Spec.VolumeName = "local-disk"
		p.Annotations[selectedNodeKey] = "original-node"
		_, err := f.pvcs().Update(t.Context(), p, metav1.UpdateOptions{})
		checkOK(t, err)
	}
	checkOK(t, f.release(t.Context(), s, holder, ""))
	return s
}

func TestPersistentWorkdirResumesAcrossControllers(t *testing.T) {
	f := newFixture(t)
	w := issueWorkdir
	first, err := f.Start(t.Context(), "first", w)
	first = must(t, first, err)
	id, reused := first.Workdir()
	if id == "" || reused {
		t.Fatal("first attempt must receive a fresh retained workdir")
	}
	checkOK(t, first.Remove(t.Context()))
	successor := *f.Backend
	w.Prior = id
	second, err := successor.Start(t.Context(), "second", w)
	second = must(t, second, err)
	if next, reused := second.Workdir(); next != id || !reused {
		t.Fatalf("resume = %q, %v", next, reused)
	}
	w.Chat = w.Issue
	chat, err := successor.Start(t.Context(), "chat", w)
	if other, reused := must(t, chat, err).Workdir(); other == id || other == "" || reused {
		t.Fatalf("chat reused issue workdir: %q, %v", other, reused)
	}
	_, err = successor.Start(t.Context(), "parallel", issueWorkdir)
	if !errors.Is(err, errSessionBusy) {
		t.Fatalf("single writer = %v", err)
	}
}

func TestSessionReservationLosesResourceVersionRace(t *testing.T) {
	f := newFixture(t)
	s := seedSession(t, f, issueWorkdir, "seed", false)
	previous := f.pvc(t.Context(), s.name)
	f.coreFake.PrependReactor("update", "persistentvolumeclaims", func(a clienttest.Action) (bool, runtime.Object, error) {
		p := a.(clienttest.UpdateAction).GetObject().(*v1.PersistentVolumeClaim)
		if p.ResourceVersion != previous.ResourceVersion || p.UID != previous.UID || p.Annotations[activeKey] != "loser" {
			t.Fatalf("reservation removed identity or precondition: %v", p)
		}
		rival := previous.DeepCopy()
		rival.Annotations[activeKey] = "winner"
		rival.ResourceVersion = "new-version"
		checkOK(t, f.objects.Update(a.GetResource(), rival, a.GetNamespace()))
		return false, nil, nil
	})
	if _, err := f.acquire(t.Context(), "loser", issueWorkdir); !errors.Is(err, errSessionBusy) {
		t.Fatalf("reservation conflict = %v", err)
	}
	if f.pvc(t.Context(), s.name).Annotations[activeKey] != "winner" {
		t.Fatal("winning holder was overwritten")
	}
}

func TestDeletingPVCIsNeverReserved(t *testing.T) {
	f := newFixture(t)
	s := seedSession(t, f, issueWorkdir, "seed", false)
	p := f.pvc(t.Context(), s.name)
	deleting := metav1.NewTime(f.now())
	p.DeletionTimestamp = &deleting
	_, err := f.pvcs().Update(t.Context(), p, metav1.UpdateOptions{})
	checkOK(t, err)
	if _, err := f.acquire(t.Context(), "attempt", issueWorkdir); !errors.Is(err, errSessionDeleting) {
		t.Fatalf("deleting PVC reservation = %v", err)
	}
}

func TestFreshGenerationCreateConflict(t *testing.T) {
	f := newFixture(t)
	f.coreFake.PrependReactor("create", "persistentvolumeclaims", func(a clienttest.Action) (bool, runtime.Object, error) {
		p := a.(clienttest.CreateAction).GetObject().(*v1.PersistentVolumeClaim)
		return true, nil, apierrors.NewAlreadyExists(a.GetResource().GroupResource(), p.Name)
	})
	if _, err := f.acquire(t.Context(), "attempt", issueWorkdir); !errors.Is(err, errSessionBusy) {
		t.Fatalf("create conflict = %v", err)
	}
}

func TestSessionQuotaRefusalLeavesExistingWorkdirsUsable(t *testing.T) {
	f := newFixture(t)
	old := seedSession(t, f, issueWorkdir, "seed", false)
	forbidden := apierrors.NewForbidden(v1.Resource("persistentvolumeclaims"), "new-workdir", errors.New("exceeded quota: session-storage"))
	f.coreFake.PrependReactor("create", "persistentvolumeclaims", func(clienttest.Action) (bool, runtime.Object, error) {
		return true, nil, forbidden
	})
	if _, err := f.Start(t.Context(), "new", execution.Workdir{Issue: "new-issue"}); !errors.Is(err, forbidden) {
		t.Fatalf("quota rejection lost its cause: %v", err)
	} else {
		requireTransient(t, err)
	}
	started, err := f.Start(t.Context(), "resume", issueWorkdir)
	id, reused := must(t, started, err).Workdir()
	if id != old.workdir || !reused {
		t.Fatalf("workdir after quota rejection = %q, reused=%t", id, reused)
	}
}

func TestSessionSelectsHighestNonSupersededGeneration(t *testing.T) {
	f := newFixture(t)
	original := seedSession(t, f, issueWorkdir, "seed", true)
	s, err := f.createSession(t.Context(), "ready", original.key, issueWorkdir, 2, false)
	ready := must(t, s, err)
	checkOK(t, f.release(t.Context(), ready, "ready", ""))
	s, err = f.createSession(t.Context(), "retired", original.key, issueWorkdir, 3, false)
	retired := must(t, s, err)
	p := f.pvc(t.Context(), retired.name)
	delete(p.Annotations, activeKey)
	p.Annotations[supersededKey] = f.stamp()
	_, err = f.pvcs().Update(t.Context(), p, metav1.UpdateOptions{})
	checkOK(t, err)
	s, err = f.acquire(t.Context(), "resume", issueWorkdir)
	if resumed := must(t, s, err); resumed.workdir != ready.workdir || !resumed.reused || resumed.nextGeneration != 4 {
		t.Fatalf("selected generation = %+v, want %s", resumed, ready.name)
	}
}
