package docker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	"github.com/gently-whitesnow/multica-sandbox/internal/instance"
	"github.com/gently-whitesnow/multica-sandbox/internal/pool"
)

// sessionLabel binds a retained workdir volume to its workspace, agent and issue or
// chat session (ADR 0015, 0017).
const sessionLabel = "io.multica-sandbox.session"

// sessionBusyWait is upstream's wait for the previous run of an (issue, agent) to
// release its workdir before a fresh one is used instead.
var sessionBusyWait = 15 * time.Second

// gcTimeout bounds one helper prune or measurement of a session volume.
var gcTimeout = 10 * time.Minute

// pressureEvery is how often Sweep reads Disk.
var pressureEvery = time.Minute

// Sessions retains one workdir volume per (controller, workspace, agent, conversation) with
// one writer at a time. Dir records last use; idle volumes past TTL, and the least
// recently used beyond Max, are removed. Closed, when set, reports when done or
// cancelled issues of a workspace were last updated; Sweep then also removes their
// idle volumes after Grace, as upstream GC drops their workdirs.
type Sessions struct {
	Dir        string
	Shared     bool
	// ContainerOwner labels transient helper containers when retained volumes use a shared owner.
	ContainerOwner string
	// Allow, when set on Shared sessions, gates collection to the slot holding the claim lock.
	Allow func() bool
	// Wake, when set, triggers an immediate collect pass when a slot acquires the active role.
	Wake       <-chan struct{}
	TTL, Grace time.Duration
	Interval   time.Duration
	Max        int
	Closed     func(ctx context.Context, workspace string, issues []string) map[string]time.Time
	// Helper prunes and measures idle volumes in Sweep. ArtifactAge, when positive, prunes
	// rebuildable outputs of volumes idle that long; Budget, when positive, bounds the
	// measured bytes of all volumes by removing the least recently used idle ones.
	Helper      string
	ArtifactAge time.Duration
	Budget      int64
	// Disk, when set, is read every pressureEvery: below the claim pause watermark idle
	// volumes are pruned, then removed, least recently used first, until it recovers.
	Disk func() (pool.Disk, error)
	// Mirrors, when set, are collected with the volumes: unused for their TTL at each
	// collection, and under the budget and pressure in one least recently used order.
	Mirrors *Mirrors
	// Reclaimed receives each collection that pruned or removed volumes or mirrors.
	Reclaimed func(Reclaim)
	mu      sync.Mutex
	busy    map[string]bool
	locks   map[string]func()
	stuckGC map[string]string
}

// Reclaim summarizes one collection. Trigger is lifetime (TTL, closed issue, Max), age
// (ArtifactAge), budget or pressure. Artifacts is what the helper deleted; Freed is the
// gain in available disk bytes, known only with Disk and approximate under concurrent writes.
// Mirrors and MirrorBytes count removed reference mirrors and their bytes.
type Reclaim struct {
	Trigger                       string
	Removed, Pruned, Mirrors      int
	Artifacts, Freed, MirrorBytes int64
}

// gcRecord is a volume's last helper result, current until the volume is used again.
type gcRecord struct {
	Pruned bool  `json:"pruned"`
	Size   int64 `json:"size"`
}

type idleVolume struct {
	name string
	used time.Time
}

func sessionName(owner string, w execution.Workdir) (string, string) {
	label := w.Workspace + "/" + w.Agent + "/" + w.Conversation()
	sum := sha256.Sum256([]byte(owner + ":session:" + label))
	return "multica-sandbox-session-" + hex.EncodeToString(sum[:16]), label
}

// acquire marks a volume busy, waiting up to sessionBusyWait for its current holder.
func (s *Sessions) acquire(ctx context.Context, name string) bool {
	ctx, cancel := context.WithTimeout(ctx, sessionBusyWait)
	defer cancel()
	for {
		if s.tryAcquire(ctx, name) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (s *Sessions) tryAcquire(ctx context.Context, name string) bool {
	s.reapStuck(ctx, name)
	s.mu.Lock()
	if s.busy[name] || ctx.Err() != nil {
		s.mu.Unlock()
		return false
	}
	if s.busy == nil {
		s.busy = map[string]bool{}
	}
	s.busy[name] = true
	s.mu.Unlock()
	if !s.Shared {
		_ = s.touch(name)
		return true
	}
	unlock := s.lockVolume(ctx, name)
	s.mu.Lock()
	if unlock == nil {
		delete(s.busy, name)
		s.mu.Unlock()
		return false
	}
	if s.locks == nil {
		s.locks = map[string]func(){}
	}
	s.locks[name] = unlock
	s.mu.Unlock()
	_ = s.touch(name)
	return true
}

func (s *Sessions) reapStuck(ctx context.Context, name string) {
	s.mu.Lock()
	container := s.stuckGC[name]
	s.mu.Unlock()
	if container == "" {
		return
	}
	data, err := command(ctx, "ps", "-aq", "--filter", "name=^/"+container+"$")
	if err != nil || len(strings.Fields(string(data))) != 0 {
		return
	}
	s.mu.Lock()
	if s.stuckGC[name] == container {
		delete(s.stuckGC, name)
		if unlock := s.locks[name]; unlock != nil {
			unlock()
			delete(s.locks, name)
		}
		delete(s.busy, name)
	}
	s.mu.Unlock()
}

func (s *Sessions) reapAllStuck(ctx context.Context) {
	s.mu.Lock()
	names := make([]string, 0, len(s.stuckGC))
	for name := range s.stuckGC {
		names = append(names, name)
	}
	s.mu.Unlock()
	for _, name := range names {
		s.reapStuck(ctx, name)
	}
	if s.Mirrors != nil {
		s.Mirrors.reapDropStuck(ctx)
	}
}
// TouchSession records a fresh last-use timestamp for a recovered session volume.
func TouchSession(dir, name string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, nil, 0600); err != nil {
		return err
	}
	now := time.Now()
	return os.Chtimes(path, now, now)
}

// A dead controller releases its flock before Docker
// necessarily removes its containers. Treat any remaining mount as busy.
func (s *Sessions) lockVolume(ctx context.Context, name string) func() {
	unlock, err := instance.Lock(filepath.Join(s.Dir, name+".lock"))
	if err != nil {
		return nil
	}
	data, err := command(ctx, "ps", "-aq", "--filter", "volume="+name)
	if err != nil || len(strings.Fields(string(data))) != 0 {
		unlock()
		return nil
	}
	return unlock
}

// release records the last use and frees the volume for the next run.
func (s *Sessions) release(name string) error {
	err := s.touch(name)
	s.mu.Lock()
	if unlock := s.locks[name]; unlock != nil {
		unlock()
		delete(s.locks, name)
	}
	delete(s.busy, name)
	s.mu.Unlock()
	return err
}

func (s *Sessions) touch(name string) error {
	path := filepath.Join(s.Dir, name)
	if err := os.WriteFile(path, nil, 0600); err != nil {
		return err
	}
	now := time.Now()
	return os.Chtimes(path, now, now)
}

// Collect removes idle session volumes of owner past the TTL, then the least
// recently used beyond Max. Volumes without a record count as used now.
func (s *Sessions) Collect(ctx context.Context, owner string) error {
	if s.Shared {
		return nil
	}
	return s.collect(ctx, owner, false)
}

// Sweep collects, including closed issues, artifacts and the budget, now and every
// Interval until ctx ends, and relieves disk pressure in between.
func (s *Sessions) Sweep(ctx context.Context, owner string, report func(error)) {
	var relieve func(context.Context) error
	if s.Disk != nil {
		relieve = func(ctx context.Context) error { return s.relieve(ctx, owner) }
	}
	sweep(ctx, s.Interval, pressureEvery, s.Wake,
		func(ctx context.Context) (bool, error) {
			s.reapAllStuck(ctx)
			return s.collectStatus(ctx, owner, true)
		},
		func(ctx context.Context) error {
			s.reapAllStuck(ctx)
			if relieve != nil {
				return relieve(ctx)
			}
			return nil
		},
		s.allowed, report)
}

func sweep(ctx context.Context, every, pressure time.Duration, wake <-chan struct{}, collect func(context.Context) (bool, error), relieve func(context.Context) error, allowed func() bool, report func(error)) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	var pressured <-chan time.Time
	if relieve != nil {
		p := time.NewTicker(pressure)
		defer p.Stop()
		pressured = p.C
	}
	var retry <-chan time.Time
	var retryTicker *time.Ticker
	stopRetry := func() {
		if retryTicker != nil {
			retryTicker.Stop()
			retryTicker = nil
			retry = nil
		}
	}
	defer stopRetry()
	runCollect := func(wantRetry bool) {
		ok, err := collect(ctx)
		if err != nil && ctx.Err() == nil {
			report(err)
		}
		if ok || (allowed != nil && !allowed()) {
			stopRetry()
		} else if wantRetry && retryTicker == nil {
			retryTicker = time.NewTicker(5 * time.Second)
			retry = retryTicker.C
		}
	}
	runRelieve := func() {
		if err := relieve(ctx); err != nil && ctx.Err() == nil {
			report(err)
		}
	}
	runCollect(false)
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			runCollect(true)
		case <-retry:
			runCollect(true)
		case <-ticker.C:
			runCollect(false)
		case <-pressured:
			runRelieve()
		}
	}
}

func (s *Sessions) list(ctx context.Context, owner string) (map[string]string, error) {
	data, err := command(ctx, "volume", "ls", "--filter", "label="+ownerLabel+"="+owner, "--filter", "label="+sessionLabel, "--format", `{{.Name}} {{.Label "`+sessionLabel+`"}}`)
	if err != nil {
		return nil, err
	}
	labels := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if name, label, _ := strings.Cut(line, " "); name != "" {
			labels[name] = label
		}
	}
	return labels, nil
}

func (s *Sessions) containerOwner(owner string) string {
	if s.ContainerOwner != "" {
		return s.ContainerOwner
	}
	return owner
}

func (s *Sessions) allowed() bool {
	return !s.Shared || s.Allow == nil || s.Allow()
}

func (s *Sessions) lockGC() (func(), bool, error) {
	if !s.Shared {
		return func() {}, true, nil
	}
	if !s.allowed() {
		return nil, false, nil
	}
	unlock, err := instance.Lock(filepath.Join(s.Dir, "gc.lock"))
	if errors.Is(err, instance.ErrInUse) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return unlock, true, nil
}

func (s *Sessions) collect(ctx context.Context, owner string, byIssue bool) error {
	_, err := s.collectStatus(ctx, owner, byIssue)
	return err
}

func (s *Sessions) collectStatus(ctx context.Context, owner string, byIssue bool) (bool, error) {
	unlock, ok, err := s.lockGC()
	if err != nil || !ok {
		return false, err
	}
	defer unlock()
	labels, err := s.list(ctx, owner)
	if err != nil {
		return true, err
	}
	checked, closed := time.Now(), map[string]time.Time{}
	if byIssue && s.Closed != nil {
		closed = s.closed(ctx, labels)
	}
	before := s.available()
	candidates, err := s.candidates(labels, closed, checked)
	kept := len(labels)
	lifetime := Reclaim{Trigger: "lifetime"}
	removeCandidate := func(c sessionCandidate) {
		s.reapStuck(ctx, c.name)
		if !s.reserve(ctx, idleVolume{c.name, c.used}) {
			return
		}
		rmErr := s.remove(ctx, c.name)
		if rmErr == nil {
			lifetime.Removed++
			kept--
			delete(labels, c.name)
		}
		err = errors.Join(err, rmErr)
		s.unreserve(c.name)
	}
	// First remove expired and closed-issue sessions, then apply the Max LRU cap to what remains.
	for _, c := range candidates {
		if !s.allowed() || ctx.Err() != nil {
			break
		}
		if c.gone {
			removeCandidate(c)
		}
	}
	if err == nil {
		for _, c := range candidates {
			if !s.allowed() || ctx.Err() != nil || kept <= s.Max {
				break
			}
			if !c.gone {
				removeCandidate(c)
			}
		}
	}
	// A mirror failure does not hold back the volumes' collection.
	var mirrorErr error
	if byIssue && s.Mirrors != nil && s.allowed() {
		mirrorErr = s.Mirrors.expire(ctx, &lifetime, s.allowed)
	}
	s.reclaimed(lifetime, before)
	if !byIssue || err != nil || !s.allowed() {
		return true, errors.Join(err, mirrorErr)
	}
	if s.ArtifactAge > 0 {
		before, age := s.available(), Reclaim{Trigger: "age"}
		idle, err := s.idle(labels)
		if err == nil {
			err = s.prune(ctx, owner, idle, time.Now().Add(-s.ArtifactAge), func() bool { return false }, &age)
		}
		s.reclaimed(age, before)
		if err != nil {
			return true, errors.Join(err, mirrorErr)
		}
	}
	if s.Budget > 0 {
		return true, errors.Join(mirrorErr, s.budget(ctx, owner, labels))
	}
	return true, mirrorErr
}

// relieve, below the claim pause watermark, prunes and then removes idle volumes and
// mirrors, least recently used first, until the disk reaches the resume watermark. Busy
// volumes and mirrors in use stay.
func (s *Sessions) relieve(ctx context.Context, owner string) error {
	unlock, ok, err := s.lockGC()
	if err != nil || !ok {
		return err
	}
	defer unlock()
	d, err := s.disk()
	if err != nil || !pool.DiskLow(d) {
		return err
	}
	labels, err := s.list(ctx, owner)
	if err != nil {
		return err
	}
	idle, err := s.idle(labels)
	if err != nil {
		return err
	}
	recovered := func() bool {
		d, err := s.disk()
		return ctx.Err() != nil || err == nil && pool.DiskRecovered(d)
	}
	r := Reclaim{Trigger: "pressure"}
	err = s.prune(ctx, owner, idle, time.Now(), recovered, &r)
	mirrors, _, mirrorErr := s.mirrors(ctx)
	err = errors.Join(err, mirrorErr)
	for _, c := range order(idle, mirrors) {
		if recovered() || !s.allowed() {
			break
		}
		err = errors.Join(err, s.reclaim(ctx, c, &r))
	}
	s.reclaimed(r, d.Available)
	return err
}

// budget measures idle volumes used since their last measurement, then removes the least
// recently used idle volumes and mirrors while the total exceeds Budget. Busy volumes and
// mirrors in use count with their last measured size.
func (s *Sessions) budget(ctx context.Context, owner string, labels map[string]string) error {
	before := s.available()
	idle, err := s.idle(labels)
	if err != nil {
		return err
	}
	sizes := map[string]int64{}
	for name := range labels {
		record, _ := s.record(name)
		sizes[name] = record.Size
	}
	for _, v := range idle {
		if !s.allowed() || ctx.Err() != nil {
			break
		}
		s.reapStuck(ctx, v.name)
		if _, current := s.record(v.name); current || !s.reserve(ctx, v) {
			continue
		}
		u, ok, gcErr := s.gc(ctx, owner, v.name, false)
		if ok {
			sizes[v.name] = u.Size
		}
		err = errors.Join(err, gcErr)
	}
	mirrors, total, mirrorErr := s.mirrors(ctx)
	err = errors.Join(err, mirrorErr)
	for _, size := range sizes {
		total += size
	}
	r := Reclaim{Trigger: "budget"}
	for _, c := range order(idle, mirrors) {
		if total <= s.Budget || ctx.Err() != nil || !s.allowed() {
			break
		}
		removed, dropped := r.Removed, r.Mirrors
		err = errors.Join(err, s.reclaim(ctx, c, &r))
		switch {
		case r.Removed > removed:
			total -= sizes[c.volume.name]
		case r.Mirrors > dropped:
			total -= c.mirror.size
		}
	}
	s.reclaimed(r, before)
	return err
}

// prune deletes rebuildable outputs of idle volumes last used before cutoff and not pruned
// since, least recently used first, until enough.
func (s *Sessions) prune(ctx context.Context, owner string, idle []idleVolume, cutoff time.Time, enough func() bool, r *Reclaim) error {
	var err error
	for _, v := range idle {
		if ctx.Err() != nil || !s.allowed() || !v.used.Before(cutoff) || enough() {
			break
		}
		s.reapStuck(ctx, v.name)
		if record, current := s.record(v.name); current && record.Pruned || !s.reserve(ctx, v) {
			continue
		}
		u, ok, gcErr := s.gc(ctx, owner, v.name, true)
		if ok {
			r.Pruned++
			r.Artifacts += u.Freed
		}
		err = errors.Join(err, gcErr)
	}
	return err
}

// reclaimable is an idle session volume or mirror; both share one least recently used
// order, since a mirror is rebuilt by one clone and a volume holds a resumable session.
type reclaimable struct {
	used   time.Time
	volume *idleVolume
	mirror *idleMirror
}

func order(volumes []idleVolume, mirrors []idleMirror) []reclaimable {
	all := []reclaimable{}
	for i := range volumes {
		all = append(all, reclaimable{used: volumes[i].used, volume: &volumes[i]})
	}
	for i := range mirrors {
		all = append(all, reclaimable{used: mirrors[i].used, mirror: &mirrors[i]})
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].used.Before(all[j].used) })
	return all
}

// mirrors lists idle mirrors and the measured bytes of all mirrors, none without Mirrors.
func (s *Sessions) mirrors(ctx context.Context) ([]idleMirror, int64, error) {
	if s.Mirrors == nil {
		return nil, 0, nil
	}
	volumes, err := s.Mirrors.volumes(ctx)
	if err != nil {
		return nil, 0, err
	}
	idle, total := s.Mirrors.idle(volumes)
	return idle, total, nil
}

func (s *Sessions) reclaim(ctx context.Context, c reclaimable, r *Reclaim) error {
	if c.mirror != nil {
		return s.Mirrors.evict(ctx, *c.mirror, r)
	}
	return s.evict(ctx, *c.volume, r)
}

// evict removes one idle volume unless an attempt took it meanwhile.
func (s *Sessions) evict(ctx context.Context, v idleVolume, r *Reclaim) error {
	if ctx.Err() != nil || !s.reserve(ctx, v) {
		return nil
	}
	err := s.remove(ctx, v.name)
	if err == nil {
		r.Removed++
	}
	s.unreserve(v.name)
	return err
}

func (s *Sessions) remove(ctx context.Context, name string) error {
	if _, err := commandWithin(ctx, RemoveTimeout, "volume", "rm", "-f", name); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(s.Dir, name+".gc")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Remove(filepath.Join(s.Dir, name))
}

// gc runs the helper on a reserved volume, records its usage and releases the volume
// unless a cut helper container may still run.
func (s *Sessions) gc(ctx context.Context, owner, name string, prune bool) (helperUsage, bool, error) {
	mode, container := "du", name+"-gc"
	if s.Shared {
		container += "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	if prune {
		mode = "prune"
	}
	var u helperUsage
	out, err := commandWithin(ctx, gcTimeout, "run", "--rm", "--name", container, "--label", ownerLabel+"="+s.containerOwner(owner), "--pull=never", "--runtime=runc",
		"--network=none", "--read-only", "--user="+AttemptUser, "--cap-drop=ALL", "--security-opt=no-new-privileges=true",
		"--memory=64m", "--pids-limit=16", "--log-driver=none", "--mount=type=volume,source="+name+",target=/work,volume-nocopy",
		"--entrypoint", "/sandbox-helper", s.Helper, mode, "/work")
	if err == nil && json.Unmarshal(out, &u) != nil {
		err = fmt.Errorf("helper %s of %s: invalid output", mode, name)
	}
	if err != nil {
		if _, rmErr := command(context.WithoutCancel(ctx), "rm", "-f", container); rmErr != nil {
			s.mu.Lock()
			if s.stuckGC == nil {
				s.stuckGC = map[string]string{}
			}
			s.stuckGC[name] = container
			s.mu.Unlock()
			return u, false, errors.Join(err, rmErr)
		}
		s.unreserve(name)
		return u, false, err
	}
	data, _ := json.Marshal(gcRecord{Pruned: prune, Size: u.Size})
	err = os.WriteFile(filepath.Join(s.Dir, name+".gc"), data, 0600)
	s.unreserve(name)
	if err == nil && u.Failed > 0 {
		err = fmt.Errorf("helper %s of %s could not remove %d entries", mode, name, u.Failed)
	}
	return u, true, err
}

// helperUsage is the output of sandbox-helper prune and du.
type helperUsage struct {
	Freed  int64 `json:"freed"`
	Size   int64 `json:"size"`
	Failed int   `json:"failed"`
}

// record returns the last helper result and whether it is newer than the last use.
func (s *Sessions) record(name string) (gcRecord, bool) {
	var r gcRecord
	path := filepath.Join(s.Dir, name)
	data, err := os.ReadFile(path + ".gc")
	info, infoErr := os.Stat(path + ".gc")
	used, usedErr := os.Stat(path)
	if err != nil || infoErr != nil || json.Unmarshal(data, &r) != nil {
		return gcRecord{}, false
	}
	return r, usedErr == nil && !info.ModTime().Before(used.ModTime())
}

// idle lists volumes that are not busy, least recently used first.
func (s *Sessions) idle(labels map[string]string) ([]idleVolume, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idle := []idleVolume{}
	for name := range labels {
		if s.busy[name] {
			continue
		}
		used, err := s.used(name)
		if err != nil {
			return nil, err
		}
		idle = append(idle, idleVolume{name, used})
	}
	sort.Slice(idle, func(i, j int) bool { return idle[i].used.Before(idle[j].used) })
	return idle, nil
}

// used returns the last use; volumes without a record count as used now.
func (s *Sessions) used(name string) (time.Time, error) {
	if info, err := os.Stat(filepath.Join(s.Dir, name)); err == nil {
		return info.ModTime(), nil
	}
	return time.Now(), s.touch(name)
}

// reserve marks an idle volume busy unless an attempt holds it or used it since listed.
func (s *Sessions) reserve(ctx context.Context, v idleVolume) bool {
	s.mu.Lock()
	if s.busy == nil {
		s.busy = map[string]bool{}
	}
	if info, err := os.Stat(filepath.Join(s.Dir, v.name)); s.busy[v.name] || err != nil || info.ModTime().After(v.used) {
		s.mu.Unlock()
		return false
	}
	s.busy[v.name] = true
	s.mu.Unlock()
	if !s.Shared {
		return true
	}
	unlock := s.lockVolume(ctx, v.name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if unlock == nil {
		delete(s.busy, v.name)
		return false
	}
	if info, err := os.Stat(filepath.Join(s.Dir, v.name)); err != nil || info.ModTime().After(v.used) {
		unlock()
		delete(s.busy, v.name)
		return false
	}
	if s.locks == nil {
		s.locks = map[string]func(){}
	}
	s.locks[v.name] = unlock
	return true
}

// unreserve frees a volume without recording a use.
func (s *Sessions) unreserve(name string) {
	s.mu.Lock()
	if unlock := s.locks[name]; unlock != nil {
		unlock()
		delete(s.locks, name)
	}
	delete(s.busy, name)
	s.mu.Unlock()
}

func (s *Sessions) disk() (pool.Disk, error) {
	d, err := s.Disk()
	if err == nil && d.Total == 0 {
		err = errors.New("host Docker filesystem unreadable")
	}
	return d, err
}

func (s *Sessions) available() uint64 {
	if s.Disk == nil {
		return 0
	}
	d, _ := s.disk()
	return d.Available
}

func (s *Sessions) reclaimed(r Reclaim, before uint64) {
	if r.Removed+r.Pruned+r.Mirrors == 0 || s.Reclaimed == nil {
		return
	}
	if after := s.available(); before > 0 && after > before {
		r.Freed = int64(after - before)
	}
	s.Reclaimed(r)
}

// closed asks each workspace only about its own session issues; keys are workspace/issue.
func (s *Sessions) closed(ctx context.Context, labels map[string]string) map[string]time.Time {
	issues := map[string][]string{}
	for _, label := range labels {
		if workspace, issue, ok := sessionIssue(label); ok {
			issues[workspace] = append(issues[workspace], issue)
		}
	}
	closed := map[string]time.Time{}
	for workspace, ids := range issues {
		for issue, updated := range s.Closed(ctx, workspace, ids) {
			closed[workspace+"/"+issue] = updated
		}
	}
	return closed
}

// sessionIssue returns the workspace and issue of an issue session; chat sessions
// (`chat:<id>`) have none, and asking Multica about them fails the whole batch.
func sessionIssue(label string) (string, string, bool) {
	parts := strings.Split(label, "/")
	return parts[0], parts[len(parts)-1], len(parts) == 3 && !strings.HasPrefix(parts[2], "chat:")
}

type sessionCandidate struct {
	name string
	used time.Time
	gone bool
}

// candidates returns idle volumes sorted least recently used first, marking those past
// TTL or belonging to issues closed Grace before checked and unused since.
func (s *Sessions) candidates(labels map[string]string, closed map[string]time.Time, checked time.Time) ([]sessionCandidate, error) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	candidates := []sessionCandidate{}
	for name, label := range labels {
		if s.busy[name] {
			continue
		}
		used, err := s.used(name)
		if err != nil {
			return nil, err
		}
		workspace, issue, _ := sessionIssue(label)
		updated, ok := closed[workspace+"/"+issue]
		gone := now.Sub(used) > s.TTL || ok && checked.Sub(updated) > s.Grace && used.Before(checked)
		candidates = append(candidates, sessionCandidate{name, used, gone})
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].used.Before(candidates[j].used) })
	return candidates, nil
}

// sessionVolume returns whether the labelled session volume existed, creating and
// initializing it otherwise. A same-named volume with other labels is refused.
func (b *Projected) sessionVolume(ctx context.Context, name, label string) (bool, error) {
	data, err := command(ctx, "volume", "ls", "-q", "--filter", "name="+name)
	if err != nil {
		return false, err
	}
	if !slices.Contains(strings.Fields(string(data)), name) {
		return false, b.ownedWorkdir(ctx, b.sessionOwner(), name, "--label", sessionLabel+"="+label)
	}
	data, err = command(ctx, "volume", "inspect", name)
	var volumes []struct{ Labels map[string]string }
	if err != nil || json.Unmarshal(data, &volumes) != nil || len(volumes) != 1 ||
		volumes[0].Labels[ownerLabel] != b.sessionOwner() || volumes[0].Labels[sessionLabel] != label {
		return false, errors.Join(err, fmt.Errorf("session volume %s is not bound to this conversation", name))
	}
	return true, nil
}
