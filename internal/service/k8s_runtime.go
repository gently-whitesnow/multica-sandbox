package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	"github.com/gently-whitesnow/multica-sandbox/internal/k8s"
	"github.com/gently-whitesnow/multica-sandbox/internal/repo"
	"k8s.io/apimachinery/pkg/api/resource"
)

func runK8s(ctx context.Context, c Config, stateDir, tokenPath string, out io.Writer) error {
	k, err := c.normalizedK8s()
	if err != nil {
		return err
	}
	startup, _ := time.ParseDuration(k.StartupTimeout)
	timeout, err := optionalDuration(c.Timeout, 0)
	if err != nil || timeout <= 0 {
		return fmt.Errorf("positive timeout required")
	}
	config, err := k8s.RESTConfig(k.Kubeconfig)
	if err != nil {
		return fmt.Errorf("load Kubernetes client configuration: %w", err)
	}
	c.Kubernetes = &k
	return k8s.WithLeader(ctx, config, k.Namespace, k.LeaseName, k.HolderIdentity, func(leader context.Context) error {
		backend, err := k8s.New(leader, k8s.Config{Namespace: k.Namespace, Template: k.Template, Owner: c.Daemon,
			StorageClass: k.StorageClass, WorkdirSize: resource.MustParse(k.WorkdirSize), StartupTimeout: startup, AttemptTimeout: timeout}, config)
		if err != nil {
			return err
		}
		return run(leader, c, stateDir, tokenPath, out, k8sRuntime{backend, k.ClusterUID})
	})
}

type k8sRuntime struct {
	*k8s.Backend
	clusterUID string
}

func (k k8sRuntime) scopeID(context.Context) (string, error) { return k.clusterUID, nil }

func (k8sRuntime) probeBackend() execution.Backend { return nil }

func (k8sRuntime) supportsLoopbackForward() bool { return false }

func (k k8sRuntime) openCodeWorkloads(_ context.Context, c Config, _ string, api issueStatus) (agentWorkloads, error) {
	retention, err := k8sRetention(c.OpenCode.Sessions, api)
	if err != nil {
		return nil, err
	}
	return &k8sWorkloads{k.Backend, c, retention}, nil
}

type k8sWorkloads struct {
	*k8s.Backend
	config    Config
	retention k8s.Retention
}

func (w *k8sWorkloads) prepare(ctx context.Context) error {
	// The template has already passed runtime validation in run.
	return w.Collect(ctx, w.retention)
}

func (*k8sWorkloads) validateConnectivity(context.Context) error { return nil }

func (*k8sWorkloads) configureForge(RelayConfig, []string) error {
	return fmt.Errorf("forge_relay requires loopback forwarding")
}

func (*k8sWorkloads) configureMirrors(*repo.Relay) (repo.Mirror, error) {
	return nil, fmt.Errorf("reference mirrors require git_relay")
}

func (w *k8sWorkloads) startMaintenance(ctx context.Context) {
	log := w.config.logger()
	go w.Sweep(ctx, w.retention, func(err error) { log.Warn("session PVC sweep failed", "error", err.Error()) })
}

func (w *k8sWorkloads) claimPolicy() (claimAdmission, error) {
	return claimAdmission{maxActive: w.config.Kubernetes.MaxConcurrent, clock: time.Now}, nil
}

func k8sRetention(s *SessionsConfig, api issueStatus) (k8s.Retention, error) {
	if s == nil {
		s = &SessionsConfig{}
	}
	ttl, ttlErr := optionalDuration(s.TTL, 72*time.Hour)
	grace, graceErr := optionalDuration(s.Grace, 24*time.Hour)
	interval, intervalErr := optionalDuration(s.Interval, 2*time.Hour)
	maximum := s.Max
	if maximum == 0 {
		maximum = 12
	}
	if err := errors.Join(ttlErr, graceErr, intervalErr); err != nil || maximum < 1 || maximum > 1024 {
		return k8s.Retention{}, fmt.Errorf("sessions require positive ttl, grace and interval and max in [1,1024]")
	}
	return k8s.Retention{TTL: ttl, Grace: grace, Interval: interval, Max: maximum, Closed: api.ClosedIssues}, nil
}
