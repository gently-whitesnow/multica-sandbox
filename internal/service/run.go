package service

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/controller"
	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	"github.com/gently-whitesnow/multica-sandbox/internal/instance"
	"github.com/gently-whitesnow/multica-sandbox/internal/metrics"
	"github.com/gently-whitesnow/multica-sandbox/internal/multica"
)

// runtimeBackend binds local state and prepares the probe and projected workloads.
// The scope ID is stored in the existing Engine field of identity.json.
type runtimeBackend interface {
	scopeID(context.Context) (string, error)
	Reconcile(context.Context) error
	Validate(context.Context) error
	probeBackend() execution.Backend
	workloadsFactory
}

func run(ctx context.Context, c Config, stateDir, tokenPath string, out io.Writer, runtime runtimeBackend) error {
	c.log = newLogger(out, c.Debug)
	if !filepath.IsAbs(stateDir) {
		return fmt.Errorf("absolute state directory required")
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return err
	}
	release, err := instance.Lock(filepath.Join(stateDir, "controller.lock"))
	if err != nil {
		return err
	}
	defer release()
	token, err := os.ReadFile(tokenPath)
	if err != nil {
		return fmt.Errorf("read controller token file: %w", err)
	}
	newClient := multica.New
	if c.AllowHTTP {
		newClient = multica.NewAllowHTTP
	}
	api, err := newClient(c.Server, strings.TrimSpace(string(token)))
	if err != nil {
		return err
	}
	if c.MetricsListen != "" {
		if c.metrics, err = metrics.New(); err != nil {
			return err
		}
		if err = c.metrics.Serve(ctx, c.MetricsListen); err != nil {
			return err
		}
	}
	api.Instrument(c.metrics, c.log)
	scopeID, err := runtime.scopeID(ctx)
	if err != nil {
		return err
	}
	scope := identity{strings.TrimRight(c.Server, "/"), c.Daemon, scopeID}
	if c.Handover != nil {
		if filepath.Clean(stateDir) == c.Handover.Dir {
			return fmt.Errorf("handover shared directory must differ from slot state")
		}
		c.handover, err = openHandover(ctx, *c.Handover, scope)
		if err != nil {
			return err
		}
		defer c.handover.journal.Close()
	}
	if err = bindState(stateDir, scope); err != nil {
		return err
	}
	outbox := filepath.Join(stateDir, "terminal-reports")
	if c.Handover != nil {
		outbox = handoverOutbox(*c.Handover, c.Handover.Slot)
		ownReplayed := false
		var peer slotRecovery
		c.handover.recoverOwn = func(ctx context.Context) (bool, error) {
			if !ownReplayed {
				ownReplayed = true
				if _, err := api.ReplayNow(ctx); err != nil {
					return false, err
				}
			}
			return settleHandover(ctx, api, c.handover.journal)
		}
		c.handover.recoverSlots = func(ctx context.Context) (bool, error) {
			return peer.peerRecovery(ctx, c, api)
		}
	}
	if err = api.UseOutbox(outbox); err != nil {
		return err
	}
	if c.handover != nil {
		api.OnTerminalReplay(c.handover.journal.Acknowledge)
	}
	duration, err := time.ParseDuration(c.Timeout)
	if err != nil || duration <= 0 {
		return fmt.Errorf("positive timeout required")
	}
	p := controller.Probe{API: api, Backend: runtime.probeBackend(), Duration: duration, Interval: time.Second, Observe: c.attemptEvent, Finished: c.finished, Started: c.started}
	if c.handover != nil {
		p.Journal = c.handover.journal
	}
	// Reconcile before validation so a missing image cannot strand old executions.
	if err = runtime.Reconcile(ctx); err != nil {
		return err
	}
	if err = runtime.Validate(ctx); err != nil {
		return err
	}
	if c.OpenCode != nil {
		launch, attempts, err := openCodeAdapter(ctx, c, stateDir, api, runtime)
		if err != nil {
			return err
		}
		p.Launch = launch.Start
		if launch.Supplements != nil {
			p.StartTask = func(ctx context.Context, task multica.Task) (bool, error) {
				if task.IssueID == "" && task.ChatSessionID == "" {
					return false, api.Start(ctx, task)
				}
				return api.StartWithSupplement(ctx, task)
			}
		}
		agentAPI := &agentFleetAPI{Client: api, inference: launch.Inference, server: strings.TrimRight(c.Server, "/")}
		p.API = agentAPI
		return serveFleet(ctx, c, stateDir, agentAPI, &p, attempts.claimPolicy)
	}
	return serveFleet(ctx, c, stateDir, api, &p, nil)
}
