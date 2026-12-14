package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/attempt"
	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	agentidentity "github.com/gently-whitesnow/multica-sandbox/internal/identity"
	"github.com/gently-whitesnow/multica-sandbox/internal/multica"
	"github.com/gently-whitesnow/multica-sandbox/internal/opencode"
	"github.com/gently-whitesnow/multica-sandbox/internal/relay"
	"github.com/gently-whitesnow/multica-sandbox/internal/repo"
)

type workloadsFactory interface {
	supportsLoopbackForward() bool
	openCodeWorkloads(context.Context, Config, string, issueStatus) (agentWorkloads, error)
}

// issueStatus is the Multica lifecycle data used by session retention.
type issueStatus interface {
	ClosedIssues(context.Context, string, []string) (map[string]time.Time, error)
}

// agentWorkloads provides the adapter launch contract and service startup hooks.
type agentWorkloads interface {
	opencode.Workloads
	prepare(context.Context) error
	validateConnectivity(context.Context) error
	configureForge(RelayConfig, []string) error
	configureMirrors(*repo.Relay) (repo.Mirror, error)
	startMaintenance(context.Context)
	claimPolicy() (claimAdmission, error)
}

// The pinned Multica checkout command calls the daemon on loopback.
func validateLoopbackRelays(c *OpenCodeConfig, factory workloadsFactory) error {
	if (c.GitRelay != nil || c.ForgeRelay != nil) && !factory.supportsLoopbackForward() {
		return fmt.Errorf("git_relay and forge_relay require a backend with loopback forwarding")
	}
	return nil
}

func openCodeAdapter(ctx context.Context, c Config, stateDir string, api *multica.Client, factory workloadsFactory) (*opencode.Adapter, agentWorkloads, error) {
	if err := validateLoopbackRelays(c.OpenCode, factory); err != nil {
		return nil, nil, err
	}
	log := c.logger()
	if err := c.OpenCode.validateCompaction(); err != nil {
		return nil, nil, err
	}
	publicProxy, err := opencode.ParseMCPPublicProxy(c.OpenCode.MCPPublicProxy)
	if err != nil {
		return nil, nil, err
	}
	watchdog, err := optionalDuration(c.OpenCode.IdleWatchdog, 10*time.Minute)
	if err != nil {
		return nil, nil, fmt.Errorf("idle_watchdog must be a positive duration")
	}
	toolWatchdog, err := optionalDuration(c.OpenCode.ToolWatchdog, 2*time.Hour)
	if err != nil {
		return nil, nil, fmt.Errorf("tool_watchdog must be a positive duration")
	}
	workloads, err := factory.openCodeWorkloads(ctx, c, stateDir, api)
	if err != nil {
		return nil, nil, err
	}
	git := c.OpenCode.GitRelay != nil
	if c.OpenCode.ForgeRelay != nil && !git {
		return nil, nil, fmt.Errorf("forge_relay requires git_relay")
	}
	if c.OpenCode.Mirrors != nil && !git {
		return nil, nil, fmt.Errorf("mirrors require git_relay")
	}
	if err = workloads.prepare(ctx); err != nil {
		return nil, nil, err
	}
	issuer, authority, err := attemptIdentity(ctx, c)
	if err != nil {
		return nil, nil, err
	}
	if err = workloads.validateConnectivity(ctx); err != nil {
		return nil, nil, err
	}
	adapter := &opencode.Adapter{Server: strings.TrimRight(c.Server, "/"), Controller: c.Daemon, Issuer: issuer, Authority: authority, Status: api, Reporter: api, Workloads: workloads, Command: c.Command, IdleWatchdog: watchdog, ToolWatchdog: toolWatchdog, MCPPublicProxy: publicProxy, CompactionMaxTokens: c.OpenCode.CompactionMaxTokens, Log: log}
	if issuer != nil || publicProxy != nil {
		adapter.MCPRelay = opencode.NewMCPRelay()
		policy := relay.Policy{Allow: opencode.MCPRelayPath, Reserved: opencode.MCPReservedHeaders, HeaderTimeout: opencode.MCPHeaderTimeout}
		if err = c.serveRelay(ctx, "MCP", adapter.MCPRelay, *c.OpenCode.MCPRelay, policy, nil, nil); err != nil {
			return nil, nil, err
		}
		adapter.MCPRelayURL = strings.TrimRight(c.OpenCode.MCPRelay.URL, "/")
	}
	if err = serveMulticaAndGitRelays(ctx, c, api, workloads, adapter); err != nil {
		return nil, nil, err
	}
	if docker, ok := workloads.(*dockerWorkloads); ok && docker.supplement && adapter.Relay != nil && len(adapter.Command) == 0 {
		adapter.Supplements = api
	}
	source, grants, err := openCodeInference(ctx, c, api)
	if err != nil {
		return nil, nil, err
	}
	if source != nil {
		adapter.Inference, adapter.InferenceRelay = source, grants
		adapter.InferenceRelayURL = strings.TrimRight(c.OpenCode.InferenceRelay.URL, "/")
	}
	workloads.startMaintenance(ctx)
	return adapter, workloads, nil
}

func serveMulticaAndGitRelays(ctx context.Context, c Config, api *multica.Client, workloads agentWorkloads, adapter *opencode.Adapter) error {
	if c.OpenCode.MulticaRelay == nil {
		return nil
	}
	grants := relay.NewGrants(multica.RelayPrefix)
	var routes map[string]http.Handler
	if c.OpenCode.GitRelay != nil {
		hosts, err := repo.ReadConfig(c.OpenCode.GitFile)
		if err != nil {
			return err
		}
		adapter.GitRelay = repo.NewRelay(c.OpenCode.GitRelay.URL, hosts)
		if err = c.serveRelay(ctx, "Git", adapter.GitRelay, *c.OpenCode.GitRelay, relay.Policy{Allow: repo.GitPath, Limit: repo.PushLimit, HeaderTimeout: repo.PushTimeout, Proxy: true}, nil, nil); err != nil {
			return err
		}
		if err = serveForge(ctx, c, adapter.GitRelay, hosts, workloads); err != nil {
			return err
		}
		// The upstream CLI authenticates checkout with its Multica relay credential.
		adapter.Checkout = &repo.Checkout{Auth: grants, Hosts: hosts, Settings: api, Git: adapter.GitRelay}
		if c.OpenCode.Mirrors != nil {
			adapter.Checkout.Mirrors, err = workloads.configureMirrors(adapter.GitRelay)
			if err != nil {
				return err
			}
		}
		routes = map[string]http.Handler{"/repo/checkout": adapter.Checkout}
	}
	if err := c.serveRelay(ctx, "Multica", grants, *c.OpenCode.MulticaRelay, relay.Policy{Allow: multica.RelayPath}, routes, nil); err != nil {
		return err
	}
	adapter.Relay = grants
	adapter.RelayURL = strings.TrimRight(c.OpenCode.MulticaRelay.URL, "/")
	return nil
}

// serveForge serves gh and glab calls for the API names of Git hosts on TLS (ADR 0015).
func serveForge(ctx context.Context, config Config, git *repo.Relay, hosts *repo.Hosts, workloads agentWorkloads) error {
	c := config.OpenCode.ForgeRelay
	if c == nil {
		return nil
	}
	if !strings.HasPrefix(c.URL, "https://") || len(hosts.APINames()) == 0 {
		return fmt.Errorf("forge_relay requires an https url and a Git host with an api")
	}
	forge, err := repo.NewForge(git)
	if err != nil {
		return err
	}
	if err = workloads.configureForge(*c, hosts.APINames()); err != nil {
		return err
	}
	return config.serveRelay(ctx, "forge", forge, *c, relay.Policy{Allow: repo.ForgePath, EncodedSlash: true}, nil, forge.TLSConfig())
}

// Message is the probe's startup hook. Agent startup belongs to /start and the
// controller log, not the user transcript; ACP reports the agent's actual output.
func (a *agentFleetAPI) Message(context.Context, string) error { return nil }
func (a *agentFleetAPI) Complete(ctx context.Context, id string, result execution.Result) error {
	return a.AgentComplete(ctx, id, result)
}

// attemptIdentity builds the MCP issuer and the attempt authority. Both are optional:
// identity_file enables managed identity; mcp_public_proxy enables public selected
// endpoints without an issuer. Both use mcp_relay; authority is independently optional.
func attemptIdentity(ctx context.Context, c Config) (opencode.Issuer, opencode.Authority, error) {
	var issuer opencode.Issuer
	var authority opencode.Authority
	if _, err := opencode.ParseMCPPublicProxy(c.OpenCode.MCPPublicProxy); err != nil {
		return nil, nil, err
	}
	if (c.OpenCode.IdentityFile != "" || c.OpenCode.MCPPublicProxy != "") != (c.OpenCode.MCPRelay != nil) {
		return nil, nil, fmt.Errorf("identity_file or mcp_public_proxy requires mcp_relay, and mcp_relay requires one of them")
	}
	if c.OpenCode.IdentityFile != "" {
		config, err := agentidentity.ReadConfig(c.OpenCode.IdentityFile)
		if err != nil {
			return nil, nil, agentidentity.ErrDenied
		}
		service, err := agentidentity.New(config, strings.TrimRight(c.Server, "/"))
		if err != nil {
			return nil, nil, err
		}
		service.SetDebug(c.debugf())
		issuer = service
	}
	if c.OpenCode.Authority != (attempt.Config{}) {
		a, err := attempt.New(c.OpenCode.Authority)
		if err != nil {
			return nil, nil, err
		}
		if err = a.Apply(ctx, attempt.Grant{Controller: c.Daemon, Action: "recover"}); err != nil {
			return nil, nil, err
		}
		authority = a
	}
	return issuer, authority, nil
}

func optionalDuration(value string, fallback time.Duration) (time.Duration, error) {
	if value == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(value)
	if err == nil && d <= 0 {
		err = fmt.Errorf("non-positive duration")
	}
	return d, err
}
