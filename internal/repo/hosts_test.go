package repo

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gently-whitesnow/multica-sandbox/internal/relay"
)

func TestDefaultHosts(t *testing.T) {
	const host = "git.example.test"
	const other = "10000000-0000-4000-8000-000000000002"
	const fresh = "10000000-0000-4000-8000-000000000003"
	password := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(password, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	shared := Host{Host: host, Username: "oauth2", PasswordFile: password, API: "https://" + host, Forge: GitLab,
		CommitName: "Shared", CommitEmail: "shared@example.test"}
	override := Host{WorkspaceID: workspace, Host: host, Upstream: "https://private.example.test",
		CommitName: "Private", CommitEmail: "private@example.test"}
	blocked := shared
	blocked.WorkspaceID = other
	blocked.PasswordFile = filepath.Join(t.TempDir(), "missing")
	h, err := NewHosts(Config{Version: 1, DefaultHosts: []Host{shared}, Hosts: []Host{override, blocked}})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{fresh, workspace, other} {
		if !h.Has(id, host) || !slices.Equal(h.gitHosts(id), []string{host}) {
			t.Fatalf("wrong host list for %s: %v", id, h.gitHosts(id))
		}
	}
	if !slices.Equal(h.APINames(), []string{host}) || !slices.Equal(h.apiHosts(fresh, GitLab), []string{host}) || len(h.apiHosts(workspace, "")) != 0 {
		t.Fatal("wrong Forge API host lists")
	}
	if origin, auth, err := h.resolve(fresh, host); err != nil || origin.Host != host || auth != "Basic "+basic("oauth2", "fixture") {
		t.Fatalf("fresh workspace did not resolve shared Git credentials: %v", err)
	}
	if api, err := h.api(fresh, host); err != nil || api.forge != GitLab || api.header != "Private-Token" || api.auth != "fixture" {
		t.Fatalf("fresh workspace did not resolve shared Forge credentials: %v", err)
	}
	if origin, auth, err := h.resolve(workspace, host); err != nil || origin.Host != "private.example.test" || auth != "" {
		t.Fatalf("workspace override did not replace default Git credentials: %v", err)
	}
	if _, err := h.api(workspace, host); !errors.Is(err, relay.ErrPolicy) {
		t.Fatalf("workspace override fell back to the shared Forge API: %v", err)
	}
	if _, _, err := h.resolve(other, host); !errors.Is(err, relay.ErrUpstreamCredential) {
		t.Fatalf("unreadable override fell back to the default: %v", err)
	}
	if _, err := h.api(other, host); !errors.Is(err, relay.ErrUpstreamCredential) {
		t.Fatalf("unreadable Forge override fell back to the default: %v", err)
	}
	if name, _ := h.Identity(workspace, "https://"+host+"/group/repo", "Agent"); name != "Private" {
		t.Fatalf("checkout identity: %q", name)
	}
	if name, _ := h.WorkspaceIdentity(fresh, "Agent"); name != "Shared" {
		t.Fatalf("workspace identity: %q", name)
	}
	if name, _ := h.WorkspaceIdentity(workspace, "Agent"); name != "Private" {
		t.Fatalf("workspace override identity: %q", name)
	}
	if h.Has(fresh, "unknown.example.test") || h.Has("", host) || len(h.gitHosts("invalid")) != 0 {
		t.Fatal("default binding matched an unknown host or invalid workspace")
	}
}

func TestDefaultHostConfigValidation(t *testing.T) {
	host := Host{Host: "git.example.test"}
	scoped := host
	scoped.WorkspaceID = workspace
	for name, cfg := range map[string]Config{
		"default only":           {Version: 1, DefaultHosts: []Host{host}},
		"legacy only":            {Version: 1, Hosts: []Host{scoped}},
		"duplicate default":      {Version: 1, DefaultHosts: []Host{host, host}},
		"default with workspace": {Version: 1, DefaultHosts: []Host{scoped}},
		"host without workspace": {Version: 1, Hosts: []Host{host}},
		"wildcard":               {Version: 1, DefaultHosts: []Host{{Host: "*.example.test"}}},
	} {
		t.Run(name, func(t *testing.T) {
			h, err := NewHosts(cfg)
			valid := name == "default only" || name == "legacy only"
			if (err == nil) != valid {
				t.Fatalf("valid=%v, got %v", valid, err)
			}
			if name == "legacy only" && h.Has("10000000-0000-4000-8000-000000000004", host.Host) {
				t.Fatal("legacy configuration started granting other workspaces")
			}
		})
	}
}

func TestReadDefaultHosts(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		want   bool
	}{
		"default only": {`{"version":1,"default_hosts":[{"host":"git.example.test"}]}`, true},
		"legacy only":  {`{"version":1,"hosts":[{"workspace_id":"` + workspace + `","host":"git.example.test"}]}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "git.json")
			if err := os.WriteFile(path, []byte(tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			h, err := ReadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if h.Has("10000000-0000-4000-8000-000000000004", "git.example.test") != tc.want {
				t.Fatalf("unexpected effective access, expected %v", tc.want)
			}
		})
	}
}
