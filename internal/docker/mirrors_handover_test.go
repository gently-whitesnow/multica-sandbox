package docker

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/instance"
	"github.com/gently-whitesnow/multica-sandbox/internal/repo"
)

type stubMirrorGrants struct{}

func (stubMirrorGrants) Serves(string, string) bool { return true }
func (stubMirrorGrants) Issue(string, string, []string) (map[string]string, error) {
	return map[string]string{}, nil
}
func (stubMirrorGrants) Revoke(string) {}

func TestSharedMirrorsShareVolumeNameAcrossSlots(t *testing.T) {
	const daemon = "10000000-0000-4000-8000-000000000001"
	blue := &Mirrors{Workloads: &Projected{Backend: Backend{Owner: "10000000-0000-4000-8000-000000000002", SessionOwner: daemon}}}
	green := &Mirrors{Workloads: &Projected{Backend: Backend{Owner: "10000000-0000-4000-8000-000000000003", SessionOwner: daemon}}}
	single := &Mirrors{Workloads: &Projected{Backend: Backend{Owner: daemon}}}
	if blue.volumeName("ws-1") != green.volumeName("ws-1") || blue.volumeName("ws-1") != single.volumeName("ws-1") {
		t.Fatalf("mirror volume names differ: blue=%s green=%s single=%s", blue.volumeName("ws-1"), green.volumeName("ws-1"), single.volumeName("ws-1"))
	}
}

func TestSharedMirrorsCoordinateUseRefreshAndDrop(t *testing.T) {
	dir := t.TempDir()
	const daemon = "10000000-0000-4000-8000-000000000001"
	const ws = "ws-1"
	const repoURL = "https://git.example.test/org/repo.git"
	key, ok := repo.MirrorKey(repoURL)
	if !ok {
		t.Fatal("invalid mirror key")
	}

	var fetches atomic.Int32
	started := make(chan struct{}, 1)
	finishFetch := make(chan struct{})
	newSlot := func(owner string) *Mirrors {
		return &Mirrors{
			Workloads: &Projected{Backend: Backend{Owner: owner, SessionOwner: daemon}},
			Git:       stubMirrorGrants{},
			Dir:       dir,
			Shared:    true,
			Refresh:   time.Hour,
			Wait:      2 * time.Second,
			Timeout:   5 * time.Second,
			TTL:       24 * time.Hour,
			fetch: func(ctx context.Context, workspace, volume, k, url string) error {
				fetches.Add(1)
				select {
				case started <- struct{}{}:
				default:
				}
				<-finishFetch
				return nil
			},
		}
	}
	blue := newSlot("10000000-0000-4000-8000-000000000002")
	green := newSlot("10000000-0000-4000-8000-000000000003")
	vol := blue.volumeName(ws)

	// Start blue's first ensure; while blue refreshes, green must not run a duplicate fetch.
	blueDone := make(chan func(), 1)
	go func() {
		_, rel, ok := blue.Ensure(t.Context(), ws, repoURL)
		if !ok {
			t.Errorf("blue.Ensure returned false")
			blueDone <- nil
			return
		}
		blueDone <- rel
	}()
	<-started

	// Green sees the stamp touched by blue and tries to refresh, but refresh.lock is held by blue.
	_, greenRel, greenOK := green.Ensure(t.Context(), ws, repoURL)
	if !greenOK {
		t.Fatal("green.Ensure should reuse stamped mirror while blue refreshes")
	}
	// While both slots hold shared use locks, an exclusive drop lock must fail.
	if unlock, err := instance.Lock(filepath.Join(dir, vol, key+".use.lock")); err == nil {
		unlock()
		t.Fatal("exclusive drop lock succeeded while checkouts held mirror")
	}
	close(finishFetch)
	blueRel := <-blueDone
	if blueRel == nil {
		t.Fatal("blue release missing")
	}
	// Wait briefly for any peer refresh goroutine to observe ErrInUse.
	time.Sleep(50 * time.Millisecond)
	if got := fetches.Load(); got != 1 {
		t.Fatalf("concurrent fetch count = %d; want 1", got)
	}
	blueRel()
	greenRel()

	// After a fresh refresh, another slot skips starting an immediate refresh.
	third := newSlot("10000000-0000-4000-8000-000000000004")
	_, thirdRel, thirdOK := third.Ensure(t.Context(), ws, repoURL)
	if !thirdOK {
		t.Fatal("third.Ensure returned false")
	}
	thirdRel()
	if got := fetches.Load(); got != 1 {
		t.Fatalf("fetch count after recent peer refresh = %d; want 1", got)
	}

	// While an exclusive drop lock is held, Ensure must skip the mirror cleanly.
	dropUnlock, err := instance.Lock(filepath.Join(dir, vol, key+".use.lock"))
	if err != nil {
		t.Fatalf("acquire exclusive drop lock after release: %v", err)
	}
	if gotKey, _, ok := blue.Ensure(t.Context(), ws, repoURL); ok || gotKey != "" {
		dropUnlock()
		t.Fatalf("Ensure succeeded while mirror was being dropped: key=%q ok=%v", gotKey, ok)
	}
	if _, err := os.Stat(filepath.Join(dir, vol, key+".refreshed")); err != nil {
		dropUnlock()
		t.Fatalf("expected .refreshed marker: %v", err)
	}
	// Simulate peer drop removing both stamp and .refreshed; blue's stale m.attempted must not suppress re-fetch.
	_ = os.Remove(filepath.Join(dir, vol, key))
	_ = os.Remove(filepath.Join(dir, vol, key+".refreshed"))
	dropUnlock()
	if _, rel, ok := blue.Ensure(t.Context(), ws, repoURL); !ok {
		t.Fatal("blue.Ensure did not refresh after peer drop")
	} else {
		rel()
	}
	if got := fetches.Load(); got != 2 {
		t.Fatalf("fetch count after peer drop = %d; want 2", got)
	}
}

func TestSharedMirrorDropSkipsMountedVolume(t *testing.T) {
	dir := t.TempDir()
	const daemon = "10000000-0000-4000-8000-000000000001"
	const ws = "ws-1"
	key, _ := repo.MirrorKey("https://git.example.test/org/repo.git")
	m := &Mirrors{
		Workloads: &Projected{Backend: Backend{Owner: "10000000-0000-4000-8000-000000000002", SessionOwner: daemon}, Helper: "helper:test"},
		Dir:       dir,
		Shared:    true,
	}
	vol := m.volumeName(ws)
	if err := os.MkdirAll(filepath.Join(dir, vol), 0700); err != nil {
		t.Fatal(err)
	}
	stamp := filepath.Join(dir, vol, key)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.WriteFile(stamp, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stamp, old, old); err != nil {
		t.Fatal(err)
	}
	mountedFlag := filepath.Join(dir, "mounted")
	if err := os.WriteFile(mountedFlag, nil, 0600); err != nil {
		t.Fatal(err)
	}
	dockerStub := `#!/bin/sh
if [ "$1" = "ps" ]; then
  if [ -f "` + mountedFlag + `" ] && printf '%s\n' "$@" | grep -q "volume=` + vol + `"; then
    printf 'surviving-attempt\n'
  fi
  exit 0
fi
if [ "$1" = "run" ]; then
  printf '{"freed":10,"size":0,"failed":0,"mirrors":{}}\n'
  exit 0
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(dockerStub), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// While a container mounts the mirror volume, drop must skip removing the key.
	var r Reclaim
	if err := m.drop(t.Context(), vol, []idleMirror{{volume: vol, key: key, used: old}}, &r); err != nil {
		t.Fatal(err)
	}
	if r.Mirrors != 0 {
		t.Fatalf("dropped %d mirrors while volume was mounted; want 0", r.Mirrors)
	}
	if _, err := os.Stat(stamp); err != nil {
		t.Fatalf("stamp removed while volume was mounted: %v", err)
	}

	// Once the container is cleaned up, drop proceeds.
	_ = os.Remove(mountedFlag)
	if err := m.drop(t.Context(), vol, []idleMirror{{volume: vol, key: key, used: old}}, &r); err != nil {
		t.Fatal(err)
	}
	if r.Mirrors != 1 {
		t.Fatalf("dropped %d mirrors after unmount; want 1", r.Mirrors)
	}
}
