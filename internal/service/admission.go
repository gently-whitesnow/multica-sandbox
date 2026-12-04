package service

import (
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/pool"
)

// claimAdmission defers claims while the backend is under pressure; paused records
// transitions for logging and refused is the last refusal subject to a cooldown.
type claimAdmission struct {
	maxActive             int
	admit                 func() (bool, string, string)
	paused                bool
	refused, pauseStarted time.Time
	pauseReason           string
	reason                string
	clock                 func() time.Time
	autoAdmission         *pool.AutoAdmission
}

func dockerAdmission(c Config, attempts *pool.Pool) (claimAdmission, error) {
	policy := claimAdmission{admit: admission(attempts, c.metrics), clock: time.Now}
	pc := c.OpenCode.Pool
	if pc == nil || !pc.AutoAdmission {
		return policy, nil
	}
	workingSet := pc.MaxWorkingSet
	if workingSet == 0 {
		workingSet = pool.DefaultMaxWorkingSet
	}
	auto := &pool.AutoAdmission{Pool: &pool.Pool{Dir: pc.CgroupDir, MaxPressure: pool.DefaultMaxPressure, MaxWorkingSet: workingSet}, DiskPath: pc.DiskPath}
	ceiling, err := attemptCeiling(pc, auto.Pool)
	auto.AttemptMax = ceiling
	policy.autoAdmission = auto
	return policy, err
}

// admissionCooldown keeps claims paused until the pool has been calm this long: under
// load the working set hovers at memory.high and single readings flap.
const admissionCooldown = 15 * time.Second

// admitted asks the pool before each claim; tasks wait in the Multica queue meanwhile.
func (f *fleet) admitted() bool {
	if f.maxActive > 0 && len(f.active) >= f.maxActive {
		return false
	}
	if f.admit == nil {
		return true
	}
	ok, reason, status := f.admit()
	now := f.clock()
	if ok && f.autoAdmission != nil {
		ok, reason, status = f.autoAdmission.Admit(len(f.active), now)
	}
	// Warmup paces starts: it neither pauses claims nor restarts the cooldown.
	if !ok && reason != pool.RefusalWarmup {
		f.refused, f.reason = now, reason
	}
	calm := now.Sub(f.refused) >= admissionCooldown
	switch {
	case calm && f.paused:
		duration := now.Sub(f.pauseStarted)
		f.metrics.PauseEnded(f.pauseReason, duration)
		f.log.Info("claims resumed", "pool", status, "reason", f.pauseReason, "pause_seconds", duration.Seconds(), "active", len(f.active))
	case !calm && !f.paused:
		f.startPause(now, reason, status)
	}
	f.paused = !calm
	f.metrics.Paused(f.paused, f.reason)
	return ok && calm
}

func (f *fleet) startPause(now time.Time, reason, status string) {
	f.pauseStarted, f.pauseReason = now, reason
	f.metrics.PauseStarted(reason)
	attrs := []any{"pool", status, "reason", reason, "active", len(f.active)}
	if reading := f.metrics.PoolSnapshot(); reading != nil && reason != pool.RefusalUnreadable {
		attrs = append(attrs, "working_set_bytes", reading.Usage, "memory_high_bytes", reading.Limit, "memory_pressure_ratio", reading.Pressure)
	}
	if reason == pool.RefusalHeadroom && f.autoAdmission != nil {
		attrs = append(attrs, "headroom_bytes", f.autoAdmission.Headroom, "estimate_bytes", f.autoAdmission.Estimate)
	}
	f.log.Warn("claims paused", attrs...)
}
