//go:build linux || darwin

package instance

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestExclusiveOwnershipAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.lock")
	release, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if extra, err := Lock(path); err == nil {
		extra()
		release()
		t.Fatal("second controller admitted")
	}
	release()
	again, err := Lock(path)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	again()
}

func TestLockSharedAllowsConcurrentReadersAndExcludesWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.lock")
	r1, err := LockShared(path)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := LockShared(path)
	if err != nil {
		r1()
		t.Fatalf("second shared lock failed: %v", err)
	}
	if w, err := Lock(path); !errors.Is(err, ErrInUse) {
		if w != nil {
			w()
		}
		r1()
		r2()
		t.Fatalf("exclusive lock while readers active = %v; want ErrInUse", err)
	}
	r1()
	if w, err := Lock(path); !errors.Is(err, ErrInUse) {
		if w != nil {
			w()
		}
		r2()
		t.Fatalf("exclusive lock while one reader active = %v; want ErrInUse", err)
	}
	r2()
	w, err := Lock(path)
	if err != nil {
		t.Fatalf("exclusive lock after readers released: %v", err)
	}
	if r3, err := LockShared(path); !errors.Is(err, ErrInUse) {
		if r3 != nil {
			r3()
		}
		w()
		t.Fatalf("shared lock while writer active = %v; want ErrInUse", err)
	}
	w()
}
