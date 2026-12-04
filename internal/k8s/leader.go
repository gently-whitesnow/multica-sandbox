package k8s

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordination "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

const (
	leaseDuration       = 60 * time.Second
	leaseRenewDeadline  = 40 * time.Second
	leaseRetryPeriod    = 5 * time.Second
	leaseRequestTimeout = 15 * time.Second
)

var errLeadershipLost = errors.New("Kubernetes Lease leadership lost")

// WithLeader runs work once, after the Lease is held. The work context is canceled
// before OnStoppedLeading fires. Let the Lease expire on shutdown so a successor
// cannot reconcile while the previous leader is still revoking grants.
func WithLeader(ctx context.Context, config *rest.Config, namespace, name, holder string, work func(context.Context) error) error {
	client, err := coordination.NewForConfig(apiClientConfig(config, leaseRequestTimeout))
	if err != nil {
		return err
	}
	return lead(ctx, &resourcelock.LeaseLock{
		LeaseMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Client:    client, LockConfig: resourcelock.ResourceLockConfig{Identity: holder},
	}, leaseDuration, leaseRenewDeadline, leaseRetryPeriod, work)
}

func lead(ctx context.Context, lease resourcelock.Interface, duration, renew, retry time.Duration, work func(context.Context) error) error {
	electionCtx, stop := context.WithCancel(ctx)
	defer stop()
	lock := &observedLease{Interface: lease, stop: stop}
	result := make(chan error, 1)
	stopped := make(chan struct{})
	elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock: lock, LeaseDuration: duration, RenewDeadline: renew, RetryPeriod: retry,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leader context.Context) {
				err := leader.Err()
				if err == nil {
					err = work(leader)
				}
				if leader.Err() != nil && ctx.Err() == nil {
					err = errors.Join(errLeadershipLost, err)
				}
				result <- err
				stop()
			},
			OnStoppedLeading: func() { close(stopped) },
		},
	})
	if err != nil {
		return err
	}
	go elector.Run(electionCtx)
	select {
	case err := <-result:
		stop()
		<-stopped
		return err
	case <-stopped:
		if !lock.held.Load() {
			return ctx.Err()
		}
		return <-result
	}
}

// Cancel at the first observation of another holder. With no successful read,
// client-go's renewal deadline still bounds the loss of API connectivity.
type observedLease struct {
	resourcelock.Interface
	stop context.CancelFunc
	held atomic.Bool
}

func (l *observedLease) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	record, data, err := l.Interface.Get(ctx)
	if err == nil && l.held.Load() && record.HolderIdentity != l.Identity() {
		l.stop()
	}
	return record, data, err
}

func (l *observedLease) Create(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	return l.observe(l.Interface.Create(ctx, record))
}

func (l *observedLease) Update(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	return l.observe(l.Interface.Update(ctx, record))
}

func (l *observedLease) observe(err error) error {
	if err == nil {
		l.held.Store(true)
	}
	return err
}
