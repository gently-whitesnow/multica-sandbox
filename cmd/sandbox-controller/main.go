package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/gently-whitesnow/multica-sandbox/internal/service"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	config := flag.String("config", "/etc/multica-sandbox/controller.json", "controller configuration")
	state := flag.String("state", "/var/lib/multica-sandbox", "persistent identity and lock directory")
	token := flag.String("token-file", "/run/secrets/multica_token", "trusted controller token file")
	flag.Parse()
	c, err := service.ReadConfig(*config)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	c.Control = controlSignals(ctx)
	return service.Run(ctx, c, *state, *token, os.Stdout)
}

// controlSignals maps SIGUSR1 (drain), SIGUSR2 (resume) and SIGHUP (graceful
// retirement) onto one ordered channel from a single os/signal stream.
//
// Operators MUST disable the container restart policy (e.g. `docker update --restart=no`)
// BEFORE sending SIGHUP so Docker does not restart a cleanly exited controller undrained;
// restore the restart policy on rollback. Send SIGUSR2 only after observing retirement
// or drain state (sandbox_claims_draining=1), because Unix signals can coalesce.
func controlSignals(ctx context.Context) <-chan service.ControlSignal {
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGHUP)
	control := make(chan service.ControlSignal, 8)
	go func() {
		defer signal.Stop(signals)
		for {
			select {
			case <-ctx.Done():
				return
			case s := <-signals:
				var cmd service.ControlSignal
				switch s {
				case syscall.SIGUSR1:
					cmd = service.ControlDrain
				case syscall.SIGUSR2:
					cmd = service.ControlResume
				case syscall.SIGHUP:
					cmd = service.ControlRetire
				default:
					continue
				}
				select {
				case control <- cmd:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return control
}
