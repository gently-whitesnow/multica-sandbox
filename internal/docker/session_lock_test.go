package docker

import (
	"context"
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
	dockerStub := `#!/bin/sh
if [ "$1" = "volume" ] && [ "$2" = "ls" ]; then
  printf 'peer-busy ws/agent/1\nidle-expired ws/agent/2\n'
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(dockerStub), 0700); err != nil {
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
	s := &Sessions{Dir: dir, Shared: true, TTL: time.Hour, Max: 1, Allow: func() bool { return allowed }}
	if _, ok, err := s.lockGC(); err != nil || ok {
		t.Fatalf("lockGC when Allow=false = %v, %v; want false, nil", ok, err)
	}
	allowed = true
	if err := s.collect(t.Context(), "owner", false); err != nil {
		t.Fatal(err)
	}
	// peer-busy must remain; idle-expired must be removed (and kept decremented only on actual removal).
	if _, err := os.Stat(filepath.Join(dir, "peer-busy")); err != nil {
		t.Fatalf("peer-busy stamp removed while locked by peer: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "idle-expired")); !os.IsNotExist(err) {
		t.Fatalf("idle-expired stamp should have been removed: %v", err)
	}
	// TouchSession updates mtime so a recovered session is not immediately expired.
	if err := TouchSession(dir, "peer-busy"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "peer-busy"))
	if err != nil || !info.ModTime().After(old) {
		t.Fatalf("TouchSession did not advance mtime: err=%v mod=%v", err, info)
	}
}

func TestCollectRemovesClosedBeforeApplyingMaxLRU(t *testing.T) {
	dir := t.TempDir()
	dockerStub := `#!/bin/sh
if [ "$1" = "volume" ] && [ "$2" = "ls" ]; then
  printf 'open-older ws/agent/i-open\nclosed-newer ws/agent/i-closed\n'
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(dockerStub), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	now := time.Now()
	older := now.Add(-40 * time.Minute)
	newer := now.Add(-20 * time.Minute)
	for name, ts := range map[string]time.Time{"open-older": older, "closed-newer": newer} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	s := &Sessions{
		Dir:   dir,
		TTL:   2 * time.Hour,
		Grace: 10 * time.Minute,
		Max:   1,
		Closed: func(_ context.Context, _ string, _ []string) map[string]time.Time {
			return map[string]time.Time{"i-closed": now.Add(-30 * time.Minute)}
		},
	}
	if err := s.collect(t.Context(), "owner", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "open-older")); err != nil {
		t.Fatalf("open-older should have been preserved when closed-newer satisfied Max=1: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "closed-newer")); !os.IsNotExist(err) {
		t.Fatalf("closed-newer should have been removed: %v", err)
	}
}

func TestCollectSkipsMaxPassWhenGoneRemovalErrors(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "removed.log")
	dockerStub := `#!/bin/sh
if [ "$1" = "volume" ] && [ "$2" = "ls" ]; then
  printf 'open-older ws/agent/i-open\nclosed-newer ws/agent/i-closed\n'
elif [ "$1" = "volume" ] && [ "$2" = "rm" ]; then
  printf '%s\n' "$4" >> "` + logFile + `"
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(dockerStub), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	now := time.Now()
	for name, ts := range map[string]time.Time{"open-older": now.Add(-40 * time.Minute), "closed-newer": now.Add(-20 * time.Minute)} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	// Make closed-newer.gc a non-empty directory so os.Remove fails after docker volume rm succeeds.
	gcDir := filepath.Join(dir, "closed-newer.gc")
	if err := os.MkdirAll(filepath.Join(gcDir, "keep"), 0700); err != nil {
		t.Fatal(err)
	}
	s := &Sessions{
		Dir:   dir,
		TTL:   2 * time.Hour,
		Grace: 10 * time.Minute,
		Max:   1,
		Closed: func(_ context.Context, _ string, _ []string) map[string]time.Time {
			return map[string]time.Time{"i-closed": now.Add(-30 * time.Minute)}
		},
	}
	if err := s.collect(t.Context(), "owner", true); err == nil {
		t.Fatal("expected error from removing non-empty .gc dir")
	}
	removed, _ := os.ReadFile(logFile)
	if string(removed) != "closed-newer\n" {
		t.Fatalf("removed volumes = %q; want only closed-newer", string(removed))
	}
}

func TestCollectStopsMaxPassAfterPartialRemovalError(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "removed.log")
	dockerStub := `#!/bin/sh
if [ "$1" = "volume" ] && [ "$2" = "ls" ]; then
  printf 'open-older ws/agent/i-1\nopen-newer ws/agent/i-2\n'
elif [ "$1" = "volume" ] && [ "$2" = "rm" ]; then
  printf '%s\n' "$4" >> "` + logFile + `"
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(dockerStub), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	now := time.Now()
	for name, ts := range map[string]time.Time{"open-older": now.Add(-40 * time.Minute), "open-newer": now.Add(-20 * time.Minute)} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "open-older.gc", "keep"), 0700); err != nil {
		t.Fatal(err)
	}
	s := &Sessions{Dir: dir, TTL: 2 * time.Hour, Max: 1}
	if err := s.collect(t.Context(), "owner", true); err == nil {
		t.Fatal("expected error from removing non-empty .gc dir")
	}
	removed, _ := os.ReadFile(logFile)
	if string(removed) != "open-older\n" {
		t.Fatalf("removed volumes = %q; want only open-older", string(removed))
	}
}
