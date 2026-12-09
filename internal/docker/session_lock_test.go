package docker

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/instance"
)

func TestSharedSessionWaitsForPreviousController(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	lock, err := instance.Lock(filepath.Join(dir, "session.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock()
	s := &Sessions{Dir: dir, Shared: true}
	result := make(chan bool, 1)
	go func() { result <- s.acquire(t.Context(), "session") }()
	select {
	case ok := <-result:
		t.Fatalf("acquire returned before predecessor released the lock: %v", ok)
	case <-time.After(100 * time.Millisecond):
	}
	if !s.acquire(t.Context(), "unrelated") {
		t.Fatal("an unrelated volume was blocked")
	}
	if err := s.release("unrelated"); err != nil {
		t.Fatal(err)
	}
	lock()
	select {
	case ok := <-result:
		if !ok {
			t.Fatal("contender did not get the released session volume")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("contender did not retry the session lock")
	}
	if err := s.release("session"); err != nil {
		t.Fatal(err)
	}
}

func TestSharedSessionGCSkipsPeerLockedVolumeAndRespectsAllow(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := time.Now().Add(-2 * time.Hour)
	for _, name := range []string{"peer-busy", "idle-expired"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	peerLock, err := instance.Lock(filepath.Join(dir, "peer-busy.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer peerLock()

	allowed := false
	s := &Sessions{Dir: dir, Shared: true, TTL: time.Hour, Max: 10, Allow: func() bool { return allowed }}
	if _, ok, err := s.lockGC(); err != nil || ok {
		t.Fatalf("lockGC when Allow=false = %v, %v; want false, nil", ok, err)
	}
	allowed = true
	labels := map[string]string{"peer-busy": "ws/agent/1", "idle-expired": "ws/agent/2"}
	doomed, err := s.plan(t.Context(), labels, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(doomed) != 1 || doomed[0] != "idle-expired" {
		t.Fatalf("doomed = %v; want [idle-expired]", doomed)
	}
	s.unreserve("idle-expired")
	if s.reserve(t.Context(), idleVolume{name: "peer-busy", used: old}) {
		t.Fatal("reserve succeeded on volume locked by peer slot")
	}
	if !s.reserve(t.Context(), idleVolume{name: "idle-expired", used: old}) {
		t.Fatal("reserve failed on unlocked idle volume")
	}
	s.unreserve("idle-expired")
}
