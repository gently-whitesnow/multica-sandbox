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
