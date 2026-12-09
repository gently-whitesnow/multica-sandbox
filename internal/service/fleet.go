package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/controller"
	"github.com/gently-whitesnow/multica-sandbox/internal/instance"
	"github.com/gently-whitesnow/multica-sandbox/internal/metrics"
	"github.com/gently-whitesnow/multica-sandbox/internal/multica"
)

type fleetAPI interface {
	Workspaces(context.Context) ([]multica.Workspace, error)
	Register(context.Context, string, string) (multica.Runtime, error)
	Recover(context.Context, string) (multica.Recovery, error)
	Heartbeat(context.Context, string) error
	ClaimBatch(context.Context, string, map[string]string, int) ([]multica.Task, error)
	Replay(context.Context) (int, error)
}
type completion struct {
	attempt, runtime string
	err              error
}

// running is an active attempt and the runtime it was claimed for.
type running struct {
	runtime string
	cancel  context.CancelFunc
}
type fleet struct {
	api          fleetAPI
	daemon, dir  string
	log          *slog.Logger
	metrics      *metrics.Metrics
	known, ready map[string]string
	served       map[string]bool
	persistClaim func(multica.Task) error
	claimTurn    *claimTurn
	recoverSlots func(context.Context) (bool, error)
	recoverOwn   func(context.Context) (bool, error)
	recoveryWait string
	rolePath     string
	// active holds attempts by key; perRuntime counts them per workspace runtime.
	active     map[string]running
	perRuntime map[string]int
	// done is unbuffered: each attempt sends once, and serve receives every active
	// attempt, also on shutdown.
	done chan completion
	claimAdmission
	// wake carries daemon WebSocket hints and connection changes from listen; runtimes
	// hands it the ready set, published the last set handed over.
	wake      chan wakeEvent
	runtimes  chan []string
	published []string
	// wsUp and wsErr keep wakeup connection logs to state changes.
	wsUp  bool
	wsErr string
	// control carries ordered drain, resume and graceful retirement commands from a
	// single signal stream.
	control  <-chan ControlSignal
	draining bool
	retiring bool
	// stopping holds controller-fatal attempt errors: no task is claimed, the other
	// attempts finish and report, then serve returns them for a restart.
	stopping error
}

// outboxPending is implemented by multica.Client to report queued, in-flight and
// quarantined terminal callbacks.
type outboxPending interface {
	Pending() (multica.OutboxState, error)
}

// wakeupAPI is the upstream daemon WebSocket (multica.Client.Wakeups).
type wakeupAPI interface {
	Wakeups(context.Context, []string, func(), func(multica.Wakeup)) error
}

// wakeEvent is a wakeup hint, or with connected/err a connection change.
type wakeEvent struct {
	multica.Wakeup
	connected bool
	err       error
}

func newFleetState(api fleetAPI, daemon, dir string, log *slog.Logger, known map[string]string) *fleet {
	return &fleet{api: api, daemon: daemon, dir: dir, log: log, known: known, ready: map[string]string{}, served: map[string]bool{},
		active: map[string]running{}, perRuntime: map[string]int{}, done: make(chan completion), claimAdmission: claimAdmission{clock: time.Now},
		wake: make(chan wakeEvent, 64), runtimes: make(chan []string, 1)}
}

func serveFleet(ctx context.Context, c Config, dir string, api fleetAPI, p *controller.Probe, policy func() (claimAdmission, error)) error {
	known, err := readRegistry(dir)
	if err != nil {
		return err
	}
	f := newFleetState(api, c.Daemon, dir, c.logger(), known)
	f.metrics, f.control = c.metrics, c.Control
	if p.Journal != nil {
		f.persistClaim = p.PersistClaim
	}
	if c.handover != nil {
		f.claimTurn = c.handover.turn
		f.recoverSlots = c.handover.recoverSlots
		f.recoverOwn = c.handover.recoverOwn
		f.rolePath = c.handover.rolePath
		f.draining, err = readSlotRole(f.rolePath, c.Handover.Standby)
		if err != nil {
			return err
		}
		f.metrics.Draining(f.draining)
	}
	if policy != nil {
		if f.claimAdmission, err = policy(); err != nil {
			return err
		}
	}
	return f.serve(ctx, p.Execute)
}

func (f *fleet) serve(ctx context.Context, execute func(context.Context, multica.Task) error) (result error) {
	if f.claimTurn != nil {
		defer f.claimTurn.release()
	}
	defer func() {
		if ctx.Err() != nil && result == ctx.Err() {
			result = nil
		}
		for _, attempt := range f.active {
			attempt.cancel()
		}
		for len(f.active) > 0 {
			completed := <-f.done
			f.finish(completed)
			if completed.err != context.Canceled {
				result = errors.Join(result, completed.err)
			}
		}
	}()
	// Queued terminal reports go first, so recovery cannot rerun finished attempts.
	f.replay(ctx)
	f.recoverStartupSlot(ctx)
	if err := f.tolerate("sync", f.sync(ctx)); err != nil {
		return err
	}
	f.metrics.Workspaces(len(f.ready))
	f.log.Info("controller ready", "workspaces", len(f.ready), "version", metrics.Version, "revision", metrics.Revision)
	if api, ok := f.api.(wakeupAPI); ok {
		listenCtx, stop := context.WithCancel(ctx)
		defer stop()
		go f.listen(listenCtx, api)
		f.publish()
	}
	poll := time.NewTicker(time.Second)
	discovery := time.NewTicker(10 * time.Second)
	heartbeat := time.NewTicker(15 * time.Second)
	replay := time.NewTicker(replayInterval)
	defer poll.Stop()
	defer discovery.Stop()
	defer heartbeat.Stop()
	defer replay.Stop()
	for {
		select {
		case <-ctx.Done():
			return f.stopping
		case completed := <-f.done:
			f.finish(completed)
			if err := f.completed(completed); err != nil {
				f.stop(err)
			}
			if f.stopping != nil && len(f.active) == 0 {
				return f.stopping
			}
			if f.retiring && len(f.active) == 0 {
				f.replay(ctx)
				if done, err := f.checkRetire(); done {
					return err
				}
			}
		case cmd := <-f.control:
			if f.rolePath != "" {
				if err := writeSlotRole(f.rolePath, cmd != ControlResume); err != nil {
					return err
				}
			}
			switch cmd {
			case ControlDrain:
				f.setDraining(true)
			case ControlResume:
				f.setDraining(false)
			case ControlRetire:
				f.setRetiring()
				if len(f.active) == 0 {
					f.replay(ctx)
					if done, err := f.checkRetire(); done {
						return err
					}
				}
			}
		case <-discovery.C:
			if err := f.tolerate("sync", f.sync(ctx)); err != nil {
				return err
			}
			f.metrics.Workspaces(len(f.ready))
			f.publish()
		case <-heartbeat.C:
			if err := f.tolerate("heartbeat", f.beat(ctx)); err != nil {
				return err
			}
			f.publish()
		case e := <-f.wake:
			if err := f.wakeup(ctx, e, execute); err != nil {
				return err
			}
		case <-poll.C:
			f.recoverStartupSlot(ctx)
			if err := f.releaseClaimTurn(); err != nil {
				return err
			}
			if err := f.tolerate("claim", f.claim(ctx, execute)); err != nil {
				return err
			}
		case <-replay.C:
			f.replay(ctx)
			if done, err := f.checkRetire(); done {
				return err
			}
		}
	}
}

// claim takes one task per workspace per round, so a busy workspace cannot starve its
// peers, until draining, pool admission or Multica stops it. Concurrency is each agent's
// max_concurrent_tasks, which Multica enforces at claim; Multica keeps the queue.
func (f *fleet) claim(ctx context.Context, execute func(context.Context, multica.Task) error) error {
	if f.draining || f.retiring || f.stopping != nil || f.recoverOwn != nil {
		return nil
	}
	if f.claimTurn != nil {
		ok, err := f.claimTurn.acquire()
		if err != nil || !ok {
			return err
		}
		if f.recoverSlots != nil {
			ok, err := f.recoverSlots(ctx)
			f.setRecoveryWait(ok, err)
			if err != nil || !ok {
				f.claimTurn.setGCReady(false)
				return nil
			}
		}
		f.claimTurn.setGCReady(true)
	}
	if f.autoAdmission != nil {
		f.autoAdmission.Observe(len(f.active), f.clock())
	}
	claimed := false
	for f.admitted() {
		scopes := map[string]string{}
		for ws, rt := range f.ready {
			if !f.served[rt] {
				scopes[rt] = ws
			}
		}
		var tasks []multica.Task
		if len(scopes) > 0 {
			var err error
			if tasks, err = f.api.ClaimBatch(ctx, f.daemon, scopes, 1); err != nil {
				return err
			}
		}
		if len(tasks) == 0 {
			clear(f.served)
			if !claimed {
				return nil
			}
			// Served workspaces may hold more work: start the next round.
			claimed = false
			continue
		}
		task, key := tasks[0], tasks[0].AttemptKey()
		if _, duplicate := f.active[key]; duplicate {
			return fmt.Errorf("claimed an attempt that is already active")
		}
		if f.persistClaim != nil {
			if err := f.persistClaim(task); err != nil {
				return fmt.Errorf("persist dispatch before execution: %w", err)
			}
		}
		runCtx, cancel := context.WithCancel(ctx)
		f.active[key] = running{task.RuntimeID, cancel}
		f.perRuntime[task.RuntimeID]++
		f.served[task.RuntimeID], claimed = true, true
		f.metrics.Active(1)
		if f.autoAdmission != nil {
			f.autoAdmission.Started(f.clock())
		}
		go func() { f.done <- completion{key, task.RuntimeID, execute(runCtx, task)} }()
	}
	return nil
}

// Reconcile already stopped this slot's old workloads. Settle them before our
// first claim, even when the persisted role never allows this slot to claim.
func (f *fleet) recoverStartupSlot(ctx context.Context) {
	if f.recoverOwn == nil {
		return
	}
	ok, err := f.recoverOwn(ctx)
	f.setRecoveryWait(ok, err)
	if ok && err == nil {
		f.recoverOwn = nil
	}
}

func (f *fleet) releaseClaimTurn() error {
	if f.claimTurn == nil || (!f.draining && !f.retiring && f.stopping == nil) {
		return nil
	}
	return f.claimTurn.releaseWhenSettled()
}

func (f *fleet) setRecoveryWait(ok bool, err error) {
	if ok && err == nil {
		if f.recoveryWait != "" {
			f.metrics.Paused(false, "")
			f.log.Info("handover recovery complete")
			f.recoveryWait = ""
		}
		return
	}
	reason := "waiting for recovery"
	if err != nil {
		reason = err.Error()
	}
	f.metrics.Paused(true, "handover_recovery")
	if f.recoveryWait != reason {
		f.log.Warn("claims held for handover recovery", "reason", reason)
		f.recoveryWait = reason
	}
}

type claimTurn struct {
	path    string
	journal *instance.Journal
	unlock  func()
	gcReady atomic.Bool
	wake    chan struct{}
}

func (c *claimTurn) gcAllowed() bool {
	return c.gcReady.Load()
}

func (c *claimTurn) setGCReady(ready bool) {
	prev := c.gcReady.Swap(ready)
	if ready && !prev && c.wake != nil {
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
}

func (c *claimTurn) acquire() (bool, error) {
	if c.unlock != nil {
		return true, nil
	}
	unlock, err := instance.Lock(c.path)
	if errors.Is(err, instance.ErrInUse) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	c.unlock = unlock
	return true, nil
}

func (c *claimTurn) releaseWhenSettled() error {
	if c.unlock == nil {
		return nil
	}
	records, err := c.journal.Pending()
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.State != instance.Started {
			return nil
		}
	}
	c.release()
	return nil
}

func (c *claimTurn) release() {
	c.gcReady.Store(false)
	if c.unlock != nil {
		c.unlock()
		c.unlock = nil
	}
}

// setDraining holds or releases claims for a controller deploy; Multica keeps the queue.
func (f *fleet) setDraining(draining bool) {
	if !draining && f.retiring {
		f.retiring = false
		f.draining = false
		f.metrics.Draining(false)
		if f.stopping != nil {
			f.log.Info("retirement cancelled; claims stay stopped until the restart", "active", len(f.active))
		} else {
			f.log.Info("retirement cancelled; claims resumed", "active", len(f.active))
		}
		return
	}
	if draining == f.draining {
		return
	}
	f.draining = draining
	if draining && f.claimTurn != nil {
		f.claimTurn.setGCReady(false)
	}
	f.metrics.Draining(draining)
	switch {
	case draining:
		f.log.Info("claims draining", "active", len(f.active))
	case f.stopping != nil:
		f.log.Info("drain released; claims stay stopped until the restart", "active", len(f.active))
	default:
		f.log.Info("claims resumed after drain", "active", len(f.active))
	}
}

// setRetiring closes claims and schedules a clean exit once active attempts and queued
// terminal reports finish; heartbeats and relays continue until exit.
func (f *fleet) setRetiring() {
	if f.retiring {
		return
	}
	f.retiring = true
	f.draining = true
	if f.claimTurn != nil {
		f.claimTurn.setGCReady(false)
	}
	f.metrics.Draining(true)
	f.log.Info("controller retiring", "active", len(f.active))
}

func (f *fleet) checkRetire() (bool, error) {
	if !f.retiring || len(f.active) > 0 {
		return false, nil
	}
	if outbox, ok := f.api.(outboxPending); ok {
		st, err := outbox.Pending()
		if err != nil {
			f.log.Warn("terminal outbox check failed during retirement", "error", err.Error())
			return false, nil
		}
		if st.Queued > 0 {
			return false, nil
		}
		if st.Quarantined > 0 {
			err := fmt.Errorf("cannot retire cleanly: %d quarantined terminal report(s) in outbox/failed", st.Quarantined)
			f.log.Error("retirement blocked by quarantined terminal reports", "quarantined", st.Quarantined)
			return true, err
		}
	}
	if f.claimTurn != nil {
		records, err := f.claimTurn.journal.Pending()
		if err != nil || len(records) != 0 {
			return true, errors.Join(err, fmt.Errorf("retirement left %d unresolved journal records", len(records)))
		}
	}
	f.log.Info("controller retired")
	return true, f.stopping
}

// stop holds claims after a controller-fatal attempt error, so it does not cancel the
// attempts still running; the restart reconciles what the failed one left (ADR 0006).
func (f *fleet) stop(err error) {
	if f.stopping == nil {
		f.metrics.Paused(true, "restart")
	}
	f.stopping = errors.Join(f.stopping, err)
	f.log.Error("claims stopped: the controller restarts once running attempts finish", "active", len(f.active), "error", err.Error())
}

// finish forgets a completed attempt.
func (f *fleet) finish(done completion) {
	if attempt, ok := f.active[done.attempt]; ok {
		attempt.cancel()
		delete(f.active, done.attempt)
		f.metrics.Active(-1)
		if f.perRuntime[attempt.runtime]--; f.perRuntime[attempt.runtime] <= 0 {
			delete(f.perRuntime, attempt.runtime)
		}
	}
}

var replayInterval = 5 * time.Second

func (f *fleet) replay(ctx context.Context) {
	delivered, err := f.api.Replay(ctx)
	if delivered > 0 {
		f.log.Info("terminal reports replayed", "reports", delivered)
	}
	if err != nil && ctx.Err() == nil {
		f.log.Warn("terminal report replay failed", "error", err.Error())
	}
}

// tolerate keeps the controller serving through transient Multica errors, as the upstream daemon does.
func (f *fleet) tolerate(stage string, err error, attrs ...any) error {
	if err == nil || !multica.Transient(err) {
		return err
	}
	f.log.Warn("deferred "+stage, append(attrs, "error", err.Error())...)
	return nil
}

// completed returns an error only for an attempt that may leave host state behind: a
// failed cleanup, a backend error (start failures join raw cleanup errors) or a task
// left running in Multica. Restart reconciles resources and recovers orphans (ADR 0006).
// Rejected tasks never arrive here: they are reported as failures.
func (f *fleet) completed(done completion) error {
	if done.err == nil || done.err == context.Canceled {
		return nil
	}
	var cleanup *controller.CleanupError
	var uncertain *controller.UncertainStartError
	if errors.As(done.err, &cleanup) || errors.As(done.err, &uncertain) {
		return done.err
	}
	if f.tolerate("attempt", done.err, "runtime", done.runtime) == nil {
		return nil
	}
	// A task refused or settled elsewhere, for example deleted between claim and start,
	// ends only its attempt; a revoked runtime is removed by its heartbeat (beat).
	if inaccessible(done.err) || multica.Conflict(done.err) {
		f.log.Warn("attempt ended", "runtime", done.runtime, "error", done.err.Error())
		return nil
	}
	return done.err
}

// publish hands listen the ready runtimes when they change.
func (f *fleet) publish() {
	ids := slices.Sorted(maps.Values(f.ready))
	if slices.Equal(ids, f.published) {
		return
	}
	f.published = ids
	select {
	case <-f.runtimes:
	default:
	}
	f.runtimes <- ids
}

// listen keeps the daemon WebSocket open for the ready runtimes, reconnecting with
// backoff and on every change of the set. Scheduled heartbeats and claim polling stay
// the correctness path; hints only make them happen now.
func (f *fleet) listen(ctx context.Context, api wakeupAPI) {
	var runtimes []string
	backoff := time.Second
	for {
		for len(runtimes) == 0 {
			select {
			case <-ctx.Done():
				return
			case runtimes = <-f.runtimes:
			}
		}
		conn, cancel := context.WithCancel(ctx)
		result := make(chan error, 1)
		started := time.Now()
		go func(ids []string) {
			result <- api.Wakeups(conn, ids, func() { f.notify(wakeEvent{connected: true}) }, func(w multica.Wakeup) { f.notify(wakeEvent{Wakeup: w}) })
		}(runtimes)
		select {
		case <-ctx.Done():
			cancel()
			return
		case runtimes = <-f.runtimes:
			cancel()
			<-result
			continue
		case err := <-result:
			cancel()
			f.notify(wakeEvent{err: err})
		}
		if time.Since(started) > 10*time.Second {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case runtimes = <-f.runtimes:
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 30*time.Second)
	}
}

// notify drops events when the loop is behind: hints are advisory.
func (f *fleet) notify(e wakeEvent) {
	select {
	case f.wake <- e:
	default:
	}
}

// wakeup acts on a hint as the upstream daemon does: a heartbeat for pending runtime
// work (model lists), a claim round for tasks, a sync for membership changes.
func (f *fleet) wakeup(ctx context.Context, e wakeEvent, execute func(context.Context, multica.Task) error) error {
	switch {
	case e.connected:
		if !f.wsUp {
			f.log.Info("wakeups connected", "runtimes", len(f.published))
		}
		f.wsUp, f.wsErr = true, ""
	case e.err != nil:
		if f.wsUp || e.err.Error() != f.wsErr {
			f.log.Warn("wakeups unavailable, polling only", "error", e.err.Error())
		}
		f.wsUp, f.wsErr = false, e.err.Error()
	case e.Event == multica.WakeupPendingWork:
		for ws, rt := range f.ready {
			if rt == e.Runtime {
				return f.tolerate("heartbeat", f.beatRuntime(ctx, ws, rt))
			}
		}
	case e.Event == multica.WakeupTask:
		return f.tolerate("claim", f.claim(ctx, execute))
	case e.Event == multica.WakeupWorkspaces:
		err := f.tolerate("sync", f.sync(ctx))
		f.publish()
		return err
	}
	return nil
}
