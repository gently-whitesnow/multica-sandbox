package service

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/gently-whitesnow/multica-sandbox/internal/docker"
	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	"github.com/gently-whitesnow/multica-sandbox/internal/multica"
	"github.com/gently-whitesnow/multica-sandbox/internal/opencode"
	"github.com/gently-whitesnow/multica-sandbox/internal/repo"
)

// Run starts the controller with the configured backend, defaulting to Docker.
func Run(ctx context.Context, c Config, stateDir, tokenPath string, out io.Writer) error {
	if err := c.checkHandover(); err != nil {
		return err
	}
	if c.Kubernetes != nil {
		return runK8s(ctx, c, stateDir, tokenPath, out)
	}
	command := c.Command
	if c.OpenCode != nil {
		command = []string{"/bin/sh"}
	}
	backend := &docker.Backend{Image: c.Image, Owner: c.Daemon, Command: command}
	if c.Handover != nil {
		backend.Owner, backend.SessionOwner = handoverOwner(c.Daemon, c.Handover.Slot), c.Daemon
		backend.TouchSession = func(vol string) error {
			return docker.TouchSession(filepath.Join(c.Handover.Dir, "sessions"), vol)
		}
	}
	return run(ctx, c, stateDir, tokenPath, out, dockerRuntime{backend})
}

type dockerRuntime struct{ *docker.Backend }

func (dockerRuntime) scopeID(ctx context.Context) (string, error) {
	return docker.EngineID(ctx)
}

func (d dockerRuntime) probeBackend() execution.Backend { return d.Backend }

func (dockerRuntime) supportsLoopbackForward() bool { return true }

type dockerWorkloads struct {
	supplement bool
	*docker.Projected
	config Config
	dir    string
}

func (d dockerRuntime) openCodeWorkloads(ctx context.Context, c Config, dir string, api issueStatus) (agentWorkloads, error) {
	workloads, err := attemptWorkloads(c.OpenCode, d.Backend)
	if err != nil {
		return nil, err
	}
	if err = configureSessions(ctx, c, dir, api, workloads, c.logger()); err != nil {
		return nil, err
	}
	if (c.OpenCode.MulticaRelay == nil) != (c.OpenCode.MulticaCLI == "") {
		return nil, fmt.Errorf("multica_relay and the digest-pinned multica_cli artifact require each other")
	}
	return &dockerWorkloads{Projected: workloads, config: c, dir: dir}, nil
}

func (w *dockerWorkloads) prepare(ctx context.Context) error {
	c := w.config
	var err error
	git := c.OpenCode.GitRelay != nil
	if git != (c.OpenCode.GitFile != "") || (git && c.OpenCode.Helper == "") || (c.OpenCode.Helper != "" && c.OpenCode.MulticaRelay == nil) {
		return fmt.Errorf("git_relay and git_file require each other and the helper; the helper requires multica_relay")
	}
	if git && !strings.HasPrefix(c.OpenCode.GitRelay.URL, "http://") {
		return fmt.Errorf("git_relay requires an http url: Git uses it as the HTTP proxy of remote aliases")
	}
	if c.OpenCode.Helper != "" {
		// The forwarder reaches the checkout endpoint on the Multica relay listener.
		if w.Forward, err = relayAddress("Multica", *c.OpenCode.MulticaRelay); err != nil {
			return err
		}
	}
	if w.Bundles, err = bundles(c.OpenCode, c.Tools); err != nil {
		return err
	}
	report, err := w.Projected.Output(ctx, opencode.ImageProbe)
	if err != nil {
		return fmt.Errorf("inspect agent image: %w", err)
	}
	w.supplement = opencode.ImageSupportsSupplement(report)
	return inspectOpenCodeImage(ctx, c, w.Projected, report, git)
}

func (w *dockerWorkloads) validateConnectivity(ctx context.Context) error {
	return w.ValidateNetwork(ctx)
}

func (w *dockerWorkloads) configureForge(config RelayConfig, hosts []string) error {
	forward, err := relayAddress("forge", config)
	if err != nil {
		return err
	}
	w.ForgeForward, w.ForgeHosts = forward, hosts
	return nil
}

func (w *dockerWorkloads) configureMirrors(git *repo.Relay) (repo.Mirror, error) {
	mirrors, err := referenceMirrors(*w.config.OpenCode.Mirrors, w.dir, w.Projected, git, w.config.logger())
	if err != nil {
		return nil, err
	}
	w.Mirrors = mirrors
	return mirrors, nil
}

func (w *dockerWorkloads) startMaintenance(ctx context.Context) {
	if w.Sessions != nil {
		log := w.config.logger()
		go w.Sessions.Sweep(ctx, w.config.Daemon, func(err error) { log.Warn("session sweep failed", "error", err.Error()) })
	}
}

func (w *dockerWorkloads) claimPolicy() (claimAdmission, error) {
	return dockerAdmission(w.config, w.Pool)
}

func inspectOpenCodeImage(ctx context.Context, c Config, workloads *docker.Projected, report []byte, git bool) error {
	revision, err := cliRevision(c.OpenCode)
	if err != nil {
		return err
	}
	if err = opencode.CheckImageRevision(report, revision, git); err != nil {
		return err
	}
	if err = opencode.CheckCompactionImage(report, c.OpenCode.CompactionMaxTokens); err != nil {
		return err
	}
	if workloads.Runtime == docker.Sysbox {
		if err = opencode.CheckEngine(report); err != nil {
			return err
		}
	}
	if err = checkTools(ctx, workloads, c.Tools); err != nil {
		return err
	}
	return workloads.Preflight(ctx)
}

var commit = regexp.MustCompile(`^[0-9a-f]{40}$`)

// cliRevision is the commit the mounted CLI artifact must report; empty without the relay.
func cliRevision(c *OpenCodeConfig) (string, error) {
	switch {
	case c.MulticaRelay == nil && c.MulticaCLIRevision != "":
		return "", fmt.Errorf("multica_cli_revision requires multica_cli")
	case c.MulticaRelay == nil:
		return "", nil
	case c.MulticaCLIRevision == "":
		return multica.UpstreamRevision, nil
	case !commit.MatchString(c.MulticaCLIRevision):
		return "", fmt.Errorf("multica_cli_revision must be a full lower-case commit hash")
	}
	return c.MulticaCLIRevision, nil
}
