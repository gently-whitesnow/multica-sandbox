package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/docker"
	"github.com/gently-whitesnow/multica-sandbox/internal/pool"
	"github.com/gently-whitesnow/multica-sandbox/internal/repo"
)

func configureSessions(ctx context.Context, c Config, stateDir string, api issueStatus, workloads *docker.Projected, log *slog.Logger) error {
	s := c.OpenCode.Sessions
	if s == nil {
		return nil
	}
	ttl, err := time.ParseDuration(s.TTL)
	interval, intervalErr := optionalDuration(s.Interval, 2*time.Hour)
	grace, graceErr := optionalDuration(s.Grace, 24*time.Hour)
	age, ageErr := optionalDuration(s.ArtifactAge, 12*time.Hour)
	var budget int64
	var budgetErr error
	if s.Budget != "" {
		budget, budgetErr = docker.ParseSize(s.Budget)
	}
	if c.OpenCode.Helper == "" || errors.Join(err, intervalErr, graceErr, ageErr, budgetErr) != nil || ttl <= 0 || s.Max < 1 || s.Max > 1024 {
		return fmt.Errorf("sessions require the helper, a positive ttl, interval, grace and artifact_age, max in [1,1024] and a budget size")
	}
	workloads.Sessions = &docker.Sessions{Dir: filepath.Join(stateDir, "sessions"), TTL: ttl, Max: s.Max, Interval: interval, Grace: grace,
		Helper: c.OpenCode.Helper, ArtifactAge: age, Budget: budget,
		Reclaimed: func(r docker.Reclaim) {
			log.Info("session volumes reclaimed", "trigger", r.Trigger, "removed", r.Removed, "pruned", r.Pruned, "pruned_bytes", r.Artifacts,
				"mirrors_removed", r.Mirrors, "mirror_bytes", r.MirrorBytes, "freed_bytes", r.Freed)
			c.metrics.Sessions(r.Trigger, r.Removed, r.Artifacts, r.Mirrors, r.MirrorBytes)
		},
		Closed: func(ctx context.Context, workspace string, issues []string) map[string]time.Time {
			// A failed check keeps the volumes (fail safe), as upstream GC skips them.
			closed, err := api.ClosedIssues(ctx, workspace, issues)
			if err != nil && ctx.Err() == nil {
				log.Warn("session issue check deferred", "workspace", workspace, "error", err.Error())
			}
			return closed
		}}
	if p := c.OpenCode.Pool; p != nil && p.DiskPath != "" {
		workloads.Sessions.Disk = func() (pool.Disk, error) { return pool.ReadDisk(p.DiskPath) }
	}
	if c.Handover != nil {
		workloads.Sessions.Dir = filepath.Join(c.Handover.Dir, "sessions")
		workloads.Sessions.Shared = true
		workloads.Sessions.ContainerOwner = workloads.Owner
		if c.handover != nil {
			workloads.Sessions.Allow = c.handover.turn.gcAllowed
			workloads.Sessions.Wake = c.handover.turn.wake
		}
	}
	if err := os.MkdirAll(workloads.Sessions.Dir, 0700); err != nil {
		return err
	}
	// Reconciliation kept session volumes; expired ones go before any attempt starts.
	return workloads.Sessions.Collect(ctx, c.Daemon)
}

// referenceMirrors configures reference mirrors, which the session sweep collects; their
// state records last use and sizes. No new mirror starts below the claim pause watermark.
func referenceMirrors(c MirrorsConfig, stateDir string, workloads *docker.Projected, git docker.MirrorGrants, log *slog.Logger) (*docker.Mirrors, error) {
	sessions := workloads.Sessions
	if sessions == nil {
		return nil, fmt.Errorf("mirrors require sessions, whose sweep collects them")
	}
	refresh, err := optionalDuration(c.Refresh, 15*time.Minute)
	wait, waitErr := optionalDuration(c.Wait, 2*time.Minute)
	timeout, timeoutErr := optionalDuration(c.Timeout, 10*time.Minute)
	ttl, ttlErr := optionalDuration(c.TTL, 720*time.Hour)
	if err = errors.Join(err, waitErr, timeoutErr, ttlErr); err != nil || wait >= repo.CheckoutTimeout || timeout < wait || ttl <= timeout {
		return nil, fmt.Errorf("mirrors require positive durations, wait below the checkout limit, timeout at least wait and ttl above it")
	}
	m := &docker.Mirrors{Workloads: workloads, Git: git, Dir: filepath.Join(stateDir, "mirrors"), Refresh: refresh, Wait: wait, Timeout: timeout, TTL: ttl,
		Report: func(err error) { log.Warn("reference mirror failed", "error", err.Error()) }}
	if sessions.Shared {
		m.Dir = filepath.Join(filepath.Dir(sessions.Dir), "mirrors")
		m.Shared = true
	}
	if disk := sessions.Disk; disk != nil {
		m.Low = func() bool { d, err := disk(); return err == nil && d.Total > 0 && pool.DiskLow(d) }
	}
	sessions.Mirrors = m
	return m, os.MkdirAll(m.Dir, 0700)
}
