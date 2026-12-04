package k8s

import (
	"context"
	"errors"
	"reflect"
	"testing"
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
	p := readyPod(f.config.Namespace, "terminating", "old-sandbox")
	p.Spec.Volumes = []v1.Volume{{VolumeSource: v1.VolumeSource{
		PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{ClaimName: claims["pod"].name},
	}}}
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
