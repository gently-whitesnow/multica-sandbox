package main

import (
	"context"
	"syscall"
	"testing"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/service"
)

// TestControlSignals pins the host deploy contract on a single ordered stream:
// SIGUSR1 drains, SIGUSR2 resumes, SIGHUP retires.
func TestControlSignals(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	control := controlSignals(ctx)
	for _, tc := range []struct {
		sig  syscall.Signal
		want service.ControlSignal
	}{
		{syscall.SIGUSR1, service.ControlDrain},
		{syscall.SIGUSR2, service.ControlResume},
		{syscall.SIGHUP, service.ControlRetire},
		{syscall.SIGUSR2, service.ControlResume},
	} {
		if err := syscall.Kill(syscall.Getpid(), tc.sig); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-control:
			if got != tc.want {
				t.Fatalf("%v: got=%v want=%v", tc.sig, got, tc.want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%v not delivered", tc.sig)
		}
	}
}
