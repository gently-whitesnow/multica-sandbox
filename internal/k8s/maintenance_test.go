package k8s

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttest "k8s.io/client-go/testing"
)

func TestReconcileDeletesOnlyOwnedSandboxAndClearsReservation(t *testing.T) {
	f := newFixture(t)
	first, err := f.Start(t.Context(), "first", issueWorkdir)
	r := must(t, first, err).(*run)
	foreign := *f.Backend
	foreign.config.Owner = "other-controller"
	second, err := foreign.Start(t.Context(), "second", issueWorkdir)
	other := must(t, second, err).(*run)
	deletes := 0
	f.dynamic.PrependReactor("delete", "sandboxes", func(a clienttest.Action) (bool, runtime.Object, error) {
		d := a.(clienttest.DeleteAction)
		pre := d.GetDeleteOptions().Preconditions
		if d.GetName() != r.name || pre == nil || pre.UID == nil || *pre.UID != r.uid {
			t.Fatalf("reconcile delete = %v", d)
		}
		deletes++
		return false, nil, nil
	})
	checkOK(t, f.Reconcile(t.Context()))
	if own, theirs := f.pvc(t.Context(), r.session.name), f.pvc(t.Context(), other.session.name); deletes != 1 ||
		own.Annotations[activeKey] != "" || theirs.Annotations[activeKey] != other.name {
		t.Fatal("reconcile did not preserve retained PVCs and foreign reservation")
	}
}

func TestCollectionProtectsBothKindsOfActiveClaims(t *testing.T) {
	f := newFixture(t)
	claims := gcClaims(t, f)
	deleted := observeGC(t, f, nil)
	now := f.now()
	cfg := Retention{TTL: 72 * time.Hour, Grace: 24 * time.Hour, Max: 4, Closed: func(_ context.Context, _ string, ids []string) (map[string]time.Time, error) {
		for _, id := range ids {
			if id == "chat:hidden" {
				t.Fatal("queried the issue API for a chat")
			}
		}
		return map[string]time.Time{"closed": now.Add(-25 * time.Hour)}, nil
	}}
	checkOK(t, f.Collect(t.Context(), cfg))
	want := []string{claims["ttl"].name, claims["closed"].name, claims["lru"].name}
	if !reflect.DeepEqual(*deleted, want) {
		t.Fatalf("deleted %v, want %v", *deleted, want)
	}
}

func gcClaims(t *testing.T, f *fixture) map[string]session {
	t.Helper()
	claims := map[string]session{}
	for name, age := range map[string]time.Duration{
		"ttl": 80 * time.Hour, "closed": 24 * time.Hour, "lru": 20 * time.Hour, "fresh": time.Hour,
		"active": 200 * time.Hour, "live": 190 * time.Hour, "pod": 180 * time.Hour,
	} {
		w := issueWorkdir
		w.Issue = name
		if name == "fresh" {
			w.Chat = "hidden"
		}
		s, err := f.acquire(t.Context(), name, w)
		claims[name] = must(t, s, err)
		p := f.pvc(t.Context(), s.name)
		p.Annotations[lastUsedKey] = f.now().Add(-age).Format(time.RFC3339)
		if name != "active" {
			delete(p.Annotations, activeKey)
		}
		_, err = f.pvcs().Update(t.Context(), p, metav1.UpdateOptions{})
		checkOK(t, err)
	}
	template, err := f.template(t.Context())
	obj, err := f.sandbox("live-sandbox", must(t, template, err), claims["live"], f.now())
	_, err = f.sandboxAPI().Create(t.Context(), must(t, obj, err), metav1.CreateOptions{})
	checkOK(t, err)
	// The API may still retain a terminating Pod after deleting the Sandbox.
	p := podWithWorkdir(f, "terminating", claims["pod"].name)
	_, err = f.core.Pods(p.Namespace).Create(t.Context(), p, metav1.CreateOptions{})
	checkOK(t, err)
	return claims
}

func observeGC(t *testing.T, f *fixture, race func(*v1.PersistentVolumeClaim) error) *[]string {
	t.Helper()
	var deleted []string
	f.coreFake.PrependReactor("delete", "persistentvolumeclaims", func(a clienttest.Action) (bool, runtime.Object, error) {
		d := a.(clienttest.DeleteAction)
		obj, err := f.objects.Get(a.GetResource(), a.GetNamespace(), d.GetName())
		p := must(t, obj, err).(*v1.PersistentVolumeClaim)
		pre := d.GetDeleteOptions().Preconditions
		if pre == nil || pre.UID == nil || pre.ResourceVersion == nil || *pre.UID != p.UID || *pre.ResourceVersion != p.ResourceVersion {
			t.Fatalf("PVC GC delete missing identity or version: %v", d)
		}
		deleted = append(deleted, p.Name)
		if race != nil {
			return true, nil, race(p)
		}
		return false, nil, nil
	})
	return &deleted
}

func TestCollectionConflictLeavesPVC(t *testing.T) {
	f := newFixture(t)
	p := seedSession(t, f, execution.Workdir{Issue: "expired"}, "seed", false)
	observeGC(t, f, func(p *v1.PersistentVolumeClaim) error {
		return apierrors.NewConflict(v1.Resource("persistentvolumeclaims"), p.Name, errors.New("just acquired"))
	})
	checkOK(t, f.Collect(t.Context(), Retention{TTL: -time.Second, Max: 12}))
	_ = f.pvc(t.Context(), p.name)
}

func TestTerminatingNodeLostPodAllowsFallbackAndProtectsPVC(t *testing.T) {
	f := newFixture(t)
	old := seedSession(t, f, issueWorkdir, "seed", true)
	pod := podWithWorkdir(f, "old-pod", old.name)
	deleting := metav1.NewTime(f.now())
	pod.DeletionTimestamp = &deleting
	pod.Status.Reason = "NodeLost"
	_, err := f.core.Pods(pod.Namespace).Create(t.Context(), pod, metav1.CreateOptions{})
	checkOK(t, err)

	started, err := f.Start(t.Context(), "next", issueWorkdir)
	r := must(t, started, err).(*run)
	if id, reused := r.Workdir(); id == "" || id == old.workdir || reused || r.session.generation != "2" {
		t.Fatalf("replacement workdir = %q, reused=%t, generation=%s", id, reused, r.session.generation)
	}
	assertSuperseded(t, f, old)

	f.now = func() time.Time { return deleting.Add(73 * time.Hour) }
	cfg := Retention{TTL: 72 * time.Hour, Grace: 24 * time.Hour, Max: 1}
	deleted := observeGC(t, f, nil)
	checkOK(t, f.Collect(t.Context(), cfg))
	if len(*deleted) != 0 {
		t.Fatalf("GC attempted to delete referenced PVCs: %v", *deleted)
	}
	checkOK(t, f.core.Pods(pod.Namespace).Delete(t.Context(), pod.Name, metav1.DeleteOptions{}))
	checkOK(t, f.Collect(t.Context(), cfg))
	if !reflect.DeepEqual(*deleted, []string{old.name}) {
		t.Fatalf("GC after Pod removal deleted %v, want %s", *deleted, old.name)
	}
}

func TestHealthyPodBlocksFallbackFromNodeLostPod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		old := seedSession(t, f, issueWorkdir, "seed", true)
		pods := f.core.Pods(f.config.Namespace)
		lost := podWithWorkdir(f, "lost-pod", old.name)
		lost.Status = v1.PodStatus{Phase: v1.PodFailed, Reason: "NodeLost"}
		_, err := pods.Create(t.Context(), lost, metav1.CreateOptions{})
		checkOK(t, err)
		_, err = pods.Create(t.Context(), podWithWorkdir(f, "healthy-pod", old.name), metav1.CreateOptions{})
		checkOK(t, err)

		_, err = f.Start(t.Context(), "next", issueWorkdir)
		requireTransient(t, err)
		if p := f.pvc(t.Context(), old.name); p.Annotations[supersededKey] != "" || p.Annotations[activeKey] != "" {
			t.Fatalf("generation changed while healthy Pod references it: %v", p.Annotations)
		}
	})
}

func podWithWorkdir(f *fixture, name, claim string) *v1.Pod {
	p := readyPod(f.config.Namespace, name, "previous-sandbox")
	p.Spec.Volumes = []v1.Volume{{Name: "workdir", VolumeSource: v1.VolumeSource{
		PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
	}}}
	return p
}

func TestReconcileDiscardsUncommittedReplacement(t *testing.T) {
	f := newFixture(t)
	s, err := f.acquire(t.Context(), "previous", issueWorkdir)
	old := must(t, s, err)
	checkOK(t, f.release(t.Context(), old, "previous", "candidate"))
	_, err = f.createSession(t.Context(), "candidate", old.key, issueWorkdir, 2, true)
	checkOK(t, err)

	// Both claims must survive an expired TTL and the count limit while the
	// candidate is pending. The old disk has no active attempt or live Pod.
	cfg := Retention{TTL: -time.Second, Max: 1}
	deleted := observeGC(t, f, nil)
	checkOK(t, f.Collect(t.Context(), cfg))
	if len(*deleted) != 0 {
		t.Fatalf("GC deleted claims during replacement: %v", *deleted)
	}
	if _, err := f.acquire(t.Context(), "parallel", issueWorkdir); !errors.Is(err, errSessionBusy) {
		t.Fatalf("reservation did not protect in-progress replacement: %v", err)
	}
	checkOK(t, f.Reconcile(t.Context()))
	assertWorkdirPreserved(t, f, old)
	if want := []string{sessionName(old.key, "2")}; !reflect.DeepEqual(*deleted, want) {
		t.Fatalf("reconcile deleted %v, want %v", *deleted, want)
	}
}
