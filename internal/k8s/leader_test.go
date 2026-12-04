package k8s

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	v1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	coordinationfake "k8s.io/client-go/kubernetes/typed/coordination/v1/fake"
	clienttest "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

func TestDefaultLeaseTimings(t *testing.T) {
	if leaseDuration != 60*time.Second || leaseRenewDeadline != 40*time.Second || leaseRetryPeriod != 5*time.Second {
		t.Fatalf("lease duration=%s, renewal deadline=%s, retry period=%s", leaseDuration, leaseRenewDeadline, leaseRetryPeriod)
	}
}

func TestLeaseGatesWorkAndLossCancelsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, lock := leaseClient()
		held := createHeldLease(t, client, lock, "previous")
		var stolen atomic.Bool
		const replacement = "replacement-pod"
		client.PrependReactor("update", "leases", func(a clienttest.Action) (bool, runtime.Object, error) {
			l := a.(clienttest.UpdateAction).GetObject().(*v1.Lease)
			if stolen.Load() && *l.Spec.HolderIdentity != replacement {
				return true, nil, apierrors.NewConflict(v1.Resource("leases"), l.Name, errors.New("lease taken"))
			}
			return false, nil, nil
		})
		started, result := make(chan struct{}), make(chan error, 1)
		go func() {
			result <- lead(t.Context(), lock, 15*time.Second, 10*time.Second, time.Second, func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			})
		}()
		synctest.Wait()
		select {
		case <-started:
			t.Fatal("work began before Lease acquisition")
		default:
		}
		checkOK(t, client.Leases(lock.LeaseMeta.Namespace).Delete(t.Context(), held.Name, metav1.DeleteOptions{}))
		<-started
		stolen.Store(true)
		stealLease(t, client, lock, replacement)
		now := time.Now()
		if err := <-result; !errors.Is(err, errLeadershipLost) || time.Since(now) >= 10*time.Second {
			t.Fatalf("explicit Lease loss took %s and returned %v", time.Since(now), err)
		}
	})
}

func TestUnconfirmedLeaseRenewalCancelsWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, lock := leaseClient()
		var offline atomic.Bool
		client.PrependReactor("*", "leases", func(clienttest.Action) (bool, runtime.Object, error) {
			if offline.Load() {
				return true, nil, apierrors.NewServiceUnavailable("offline")
			}
			return false, nil, nil
		})
		err := lead(t.Context(), lock, leaseDuration, leaseRenewDeadline, leaseRetryPeriod, func(ctx context.Context) error {
			started := time.Now()
			offline.Store(true)
			<-ctx.Done()
			if elapsed := time.Since(started); elapsed < 40*time.Second || elapsed > 45*time.Second {
				t.Errorf("lost leadership after %s", elapsed)
			}
			return ctx.Err()
		})
		if !errors.Is(err, errLeadershipLost) {
			t.Fatalf("renewal failure returned %v", err)
		}
	})
}

func leaseClient() (*coordinationfake.FakeCoordinationV1, *resourcelock.LeaseLock) {
	f := &clienttest.Fake{}
	f.AddReactor("*", "*", clienttest.ObjectReaction(clienttest.NewObjectTracker(scheme.Scheme, scheme.Codecs.UniversalDecoder())))
	client := &coordinationfake.FakeCoordinationV1{Fake: f}
	return client, &resourcelock.LeaseLock{
		Client: client, LeaseMeta: metav1.ObjectMeta{Name: "multica-sandbox-daemon", Namespace: "agent-sandboxes"},
		LockConfig: resourcelock.ResourceLockConfig{Identity: "test-pod-uid"},
	}
}

func createHeldLease(t *testing.T, client *coordinationfake.FakeCoordinationV1, lock *resourcelock.LeaseLock, holder string) *v1.Lease {
	t.Helper()
	duration := int32(15)
	p, err := client.Leases(lock.LeaseMeta.Namespace).Create(t.Context(), &v1.Lease{ObjectMeta: lock.LeaseMeta,
		Spec: v1.LeaseSpec{HolderIdentity: &holder, LeaseDurationSeconds: &duration}}, metav1.CreateOptions{})
	return must(t, p, err)
}

func stealLease(t *testing.T, client *coordinationfake.FakeCoordinationV1, lock *resourcelock.LeaseLock, holder string) {
	t.Helper()
	leases := client.Leases(lock.LeaseMeta.Namespace)
	p, err := leases.Get(t.Context(), lock.LeaseMeta.Name, metav1.GetOptions{})
	p = must(t, p, err)
	p.Spec.HolderIdentity = &holder
	_, err = leases.Update(t.Context(), p, metav1.UpdateOptions{})
	checkOK(t, err)
}
