package service

import (
	"strings"
	"testing"

	"github.com/gently-whitesnow/multica-sandbox/internal/docker"
	"github.com/gently-whitesnow/multica-sandbox/internal/multica"
)

func TestMulticaRelayRequiresCLIArtifact(t *testing.T) {
	relay := &RelayConfig{Listen: ":8091", URL: "http://multica-relay:8091"}
	for _, c := range []OpenCodeConfig{{MulticaRelay: relay}, {MulticaCLI: "example.invalid/cli@sha256:" + strings.Repeat("a", 64)}} {
		if _, _, err := openCodeAdapter(t.Context(), Config{OpenCode: &c}, t.TempDir(), nil, dockerRuntime{&docker.Backend{}}); err == nil || !strings.Contains(err.Error(), "require each other") {
			t.Fatalf("relay and CLI artifact accepted separately: %v", err)
		}
	}
}

func TestRepositoryCheckoutRequiresHelperAndRelays(t *testing.T) {
	relay := &RelayConfig{Listen: ":8093", URL: "http://git-relay:8093"}
	cli := "example.invalid/cli@sha256:" + strings.Repeat("a", 64)
	multica := &RelayConfig{Listen: ":8091", URL: "http://multica-relay:8091"}
	for name, c := range map[string]OpenCodeConfig{
		"relay only":     {GitRelay: relay, Helper: cli, MulticaRelay: multica, MulticaCLI: cli},
		"file only":      {GitFile: "/etc/git.json", Helper: cli, MulticaRelay: multica, MulticaCLI: cli},
		"no helper":      {GitRelay: relay, GitFile: "/etc/git.json", MulticaRelay: multica, MulticaCLI: cli},
		"helper only":    {Helper: cli},
		"no multica cli": {GitRelay: relay, GitFile: "/etc/git.json", Helper: cli},
		"forge only":     {ForgeRelay: &RelayConfig{Listen: ":8094", URL: "https://git-relay:8094"}, Helper: cli, MulticaRelay: multica, MulticaCLI: cli},
		"https relay":    {GitRelay: &RelayConfig{Listen: ":8093", URL: "https://git-relay:8093"}, GitFile: "/etc/git.json", Helper: cli, MulticaRelay: multica, MulticaCLI: cli},
	} {
		if _, _, err := openCodeAdapter(t.Context(), Config{OpenCode: &c}, t.TempDir(), nil, dockerRuntime{&docker.Backend{}}); err == nil || !strings.Contains(err.Error(), "require") {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
}

type runtimeWithoutLoopback struct{ runtimeBackend }

func (runtimeWithoutLoopback) supportsLoopbackForward() bool { return false }

func TestRepositoryRelaysRequireLoopbackForwarding(t *testing.T) {
	git := &RelayConfig{URL: "http://git-relay:8093"}
	forge := &RelayConfig{URL: "https://forge-relay:8094"}
	for name, config := range map[string]OpenCodeConfig{
		"git":   {GitRelay: git},
		"forge": {ForgeRelay: forge},
		"both":  {GitRelay: git, ForgeRelay: forge},
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateLoopbackRelays(&config, dockerRuntime{}); err != nil {
				t.Fatalf("Docker failed the loopback capability check: %v", err)
			}
			// The unsupported backend has no workload factory to invoke at startup.
			_, _, err := openCodeAdapter(t.Context(), Config{OpenCode: &config}, t.TempDir(), nil, runtimeWithoutLoopback{})
			if err == nil || !strings.Contains(err.Error(), "require a backend with loopback forwarding") {
				t.Fatalf("unexpected adapter startup error: %v", err)
			}
		})
	}
}

func TestSessionsRequireHelperAndBounds(t *testing.T) {
	helper := "example.invalid/helper@sha256:" + strings.Repeat("a", 64)
	for name, c := range map[string]OpenCodeConfig{
		"no helper": {Sessions: &SessionsConfig{TTL: "72h", Max: 8}},
		"no ttl":    {Helper: helper, Sessions: &SessionsConfig{Max: 8}},
		"no max":    {Helper: helper, Sessions: &SessionsConfig{TTL: "72h"}},
		"huge max":  {Helper: helper, Sessions: &SessionsConfig{TTL: "72h", Max: 4096}},
		"interval":  {Helper: helper, Sessions: &SessionsConfig{TTL: "72h", Max: 8, Interval: "0s"}},
		"grace":     {Helper: helper, Sessions: &SessionsConfig{TTL: "72h", Max: 8, Grace: "soon"}},
		"age":       {Helper: helper, Sessions: &SessionsConfig{TTL: "72h", Max: 8, ArtifactAge: "-1h"}},
		"budget":    {Helper: helper, Sessions: &SessionsConfig{TTL: "72h", Max: 8, Budget: "40%"}},
	} {
		if _, _, err := openCodeAdapter(t.Context(), Config{OpenCode: &c}, t.TempDir(), nil, dockerRuntime{&docker.Backend{}}); err == nil || !strings.Contains(err.Error(), "sessions require") {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
}

func TestCLIRevision(t *testing.T) {
	relay := &RelayConfig{Listen: ":8091", URL: "http://multica-relay:8091"}
	fork := strings.Repeat("c", 40)
	for _, test := range []struct {
		c    OpenCodeConfig
		want string
		ok   bool
	}{
		{OpenCodeConfig{}, "", true},
		{OpenCodeConfig{MulticaRelay: relay}, multica.UpstreamRevision, true},
		{OpenCodeConfig{MulticaRelay: relay, MulticaCLIRevision: fork}, fork, true},
		{OpenCodeConfig{MulticaCLIRevision: fork}, "", false},
		{OpenCodeConfig{MulticaRelay: relay, MulticaCLIRevision: "v0.5.2"}, "", false},
		{OpenCodeConfig{MulticaRelay: relay, MulticaCLIRevision: strings.ToUpper(fork)}, "", false},
	} {
		got, err := cliRevision(&test.c)
		if (err == nil) != test.ok || got != test.want {
			t.Fatalf("%+v: %q %v", test.c.MulticaCLIRevision, got, err)
		}
	}
}
