// Package repo serves upstream repository checkout inside attempts and mediates their
// Git smart HTTP (ADR 0015). Host credentials stay in controller memory and files.
package repo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/gently-whitesnow/multica-sandbox/internal/relay"
)

// Config binds Git hosts to workspace-scoped or explicitly shared credentials. Files are reread per request,
// so external issuers can rotate them.
type Config struct {
	Version      int    `json:"version"`
	AllowHTTP    bool   `json:"allow_http,omitempty"`
	Hosts        []Host `json:"hosts"`
	DefaultHosts []Host `json:"default_hosts,omitempty"`
}

// Host is the claim URL host, e.g. github.com. Upstream defaults to https://<host>.
// PasswordFile, with Username, sends HTTP basic authentication; without it the host
// is fetched anonymously. CommitName and CommitEmail are the commit identity of its
// checkouts, for example a GitHub App bot; they default to the agent name and
// DefaultEmail. API, with a password file, is the forge API origin (for example
// https://api.github.com) that gh reaches through the forge relay.
type Host struct {
	WorkspaceID  string `json:"workspace_id,omitempty"`
	Host         string `json:"host"`
	Upstream     string `json:"upstream,omitempty"`
	Username     string `json:"username,omitempty"`
	PasswordFile string `json:"password_file,omitempty"`
	CommitName   string `json:"commit_name,omitempty"`
	CommitEmail  string `json:"commit_email,omitempty"`
	API          string `json:"api,omitempty"`
	// Forge is the API kind behind API: github (gh, default) or gitlab (glab).
	Forge string `json:"forge,omitempty"`
	// APIAuth sends a gitlab password as private-token (default) or bearer.
	APIAuth string `json:"api_auth,omitempty"`
}

// Forge kinds.
const (
	GitHub = "github"
	GitLab = "gitlab"
)

// DefaultEmail is the commit email of hosts without a configured identity.
const DefaultEmail = "agent@multica-sandbox.invalid"

var (
	uuid     = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	hostName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?(:[0-9]{1,5})?$`)
)

type binding struct {
	origin             *url.URL
	username, password string
	name, email        string
	api                *url.URL
	forge, auth        string
}

// Hosts resolves (workspace, host) to an upstream origin and authorization.
type Hosts struct{ bindings map[[2]string]binding }

func ReadConfig(path string) (*Hosts, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open Git host configuration: %w", err)
	}
	defer f.Close()
	var c Config
	dec := json.NewDecoder(io.LimitReader(f, 65537))
	dec.DisallowUnknownFields()
	if dec.Decode(&c) != nil || dec.Decode(&struct{}{}) != io.EOF {
		return nil, errors.New("invalid Git host configuration")
	}
	return NewHosts(c)
}

func NewHosts(c Config) (*Hosts, error) {
	count := len(c.Hosts) + len(c.DefaultHosts)
	if c.Version != 1 || count == 0 || count > 256 {
		return nil, errors.New("Git host configuration version 1 with 1-256 hosts required")
	}
	h := &Hosts{bindings: map[[2]string]binding{}}
	for i, host := range slices.Concat(c.Hosts, c.DefaultHosts) {
		if i < len(c.Hosts) && !uuid.MatchString(host.WorkspaceID) || i >= len(c.Hosts) && host.WorkspaceID != "" {
			return nil, errors.New("Git hosts require a workspace UUID; default_hosts must not specify a workspace")
		}
		key := [2]string{host.WorkspaceID, host.Host}
		upstream := host.Upstream
		if upstream == "" {
			upstream = "https://" + host.Host
		}
		upstreamOrigin, valid := httpOrigin(upstream, c.AllowHTTP)
		var api *url.URL
		if host.API != "" {
			// gh reaches the API by the forge's own name, so the host cannot carry a port.
			var ok bool
			api, ok = httpOrigin(host.API, c.AllowHTTP)
			valid = valid && ok && host.PasswordFile != "" && !strings.Contains(host.Host, ":")
		}
		forge, auth, err := apiPolicy(host)
		if err != nil {
			return nil, fmt.Errorf("Git host %.64q: %w", host.Host, err)
		}
		if !hostName.MatchString(host.Host) || !valid || h.bindings[key].origin != nil ||
			(host.PasswordFile != "" && (!filepath.IsAbs(host.PasswordFile) || host.Username == "" || strings.ContainsAny(host.Username, ":\r\n\x00"))) ||
			(host.PasswordFile == "" && host.Username != "") || (host.CommitName == "") != (host.CommitEmail == "") ||
			!plain(host.CommitName) || !plain(host.CommitEmail) || strings.ContainsAny(host.CommitEmail, " <>") {
			return nil, fmt.Errorf("Git host %.64q: unique workspace and host, HTTPS upstream and API origins, a username with an absolute password file and a plain commit name with email required", host.Host)
		}
		h.bindings[key] = binding{origin: upstreamOrigin, username: host.Username, password: host.PasswordFile, name: host.CommitName, email: host.CommitEmail, api: api, forge: forge, auth: auth}
	}
	return h, nil
}

func httpOrigin(raw string, allowHTTP bool) (*url.URL, bool) {
	u, err := url.Parse(raw)
	valid := err == nil && (u.Scheme == "https" || (allowHTTP && u.Scheme == "http")) && u.Host != "" &&
		u.User == nil && u.RawQuery == "" && u.Fragment == "" && (u.Path == "" || u.Path == "/")
	if !valid {
		return nil, false
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, true
}

// APIName is the name gh calls for a forge host: api.github.com for github.com, the
// host itself (Enterprise Server, /api/v3) otherwise.
func APIName(host string) string {
	if host == "github.com" {
		return "api.github.com"
	}
	return host
}

// APINames lists the forge API names of every binding with an API, sorted.
func (h *Hosts) APINames() []string {
	names := []string{}
	for key, b := range h.bindings {
		if b.api != nil {
			names = append(names, APIName(key[1]))
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// apiHosts lists the workspace's forge hosts with an API of the forge kind ("" for any).
func (h *Hosts) apiHosts(workspace, forge string) []string {
	hosts := []string{}
	for _, host := range h.gitHosts(workspace) {
		if b, _ := h.lookup(workspace, host); b.api != nil && (forge == "" || b.forge == forge) {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

// upstreamAPI is a resolved forge API: its origin, kind and credential header.
type upstreamAPI struct {
	origin              *url.URL
	forge, header, auth string
}

// api resolves the workspace's forge API by the name the CLI called, with its credential:
// "token" for GitHub as gh sends it, PRIVATE-TOKEN or a bearer for GitLab.
func (h *Hosts) api(workspace, name string) (upstreamAPI, error) {
	for _, host := range h.apiHosts(workspace, "") {
		if APIName(host) == name {
			b, _ := h.lookup(workspace, host)
			password, ok := secret(b.password)
			out := upstreamAPI{origin: b.api, forge: b.forge, header: "Authorization", auth: "token " + password}
			switch {
			case b.forge == GitLab && b.auth == "bearer":
				out.auth = "Bearer " + password
			case b.forge == GitLab:
				out.header, out.auth = "Private-Token", password
			}
			if !ok {
				return upstreamAPI{}, relay.ErrUpstreamCredential
			}
			return out, nil
		}
	}
	return upstreamAPI{}, relay.ErrPolicy
}

// gitHosts lists the workspace's effective Git hosts, sorted.
func (h *Hosts) gitHosts(workspace string) []string {
	hosts := []string{}
	if !uuid.MatchString(workspace) {
		return hosts
	}
	for key := range h.bindings {
		if key[0] == workspace || key[0] == "" {
			hosts = append(hosts, key[1])
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

func (h *Hosts) lookup(workspace, host string) (binding, bool) {
	if !uuid.MatchString(workspace) {
		return binding{}, false
	}
	if b, ok := h.bindings[[2]string{workspace, host}]; ok {
		return b, true
	}
	b, ok := h.bindings[[2]string{"", host}]
	return b, ok
}

// Has reports whether the workspace has a binding for host.
func (h *Hosts) Has(workspace, host string) bool {
	_, ok := h.lookup(workspace, host)
	return ok
}

// Identity is the commit identity for a claim repository URL of the workspace.
func (h *Hosts) Identity(workspace, repository, agent string) (string, string) {
	if host, _, _, ok := repoKey(repository); ok && h != nil {
		if b, _ := h.lookup(workspace, host); b.name != "" {
			return b.name, b.email
		}
	}
	return agentIdentity(agent)
}

// WorkspaceIdentity is the identity the workspace's hosts configure when they agree on
// one, else the agent identity checkouts of unconfigured hosts use.
func (h *Hosts) WorkspaceIdentity(workspace, agent string) (string, string) {
	var name, email string
	for _, host := range h.gitHosts(workspace) {
		b, _ := h.lookup(workspace, host)
		if b.name == "" {
			continue
		}
		if name != "" && (b.name != name || b.email != email) {
			return agentIdentity(agent)
		}
		name, email = b.name, b.email
	}
	if name == "" {
		return agentIdentity(agent)
	}
	return name, email
}

func agentIdentity(agent string) (string, string) {
	name := strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '<' || r == '>' {
			return ' '
		}
		return r
	}, agent)), " ")
	if name == "" || len(name) > 256 {
		name = "Multica agent"
	}
	return name, DefaultEmail
}

// apiPolicy validates the forge kind and the GitLab credential header.
func apiPolicy(host Host) (string, string, error) {
	forge := host.Forge
	if forge == "" {
		forge = GitHub
	}
	if (forge != GitHub && forge != GitLab) || (forge == GitLab && host.Host == "github.com") ||
		(host.APIAuth != "" && (forge != GitLab || host.APIAuth != "private-token" && host.APIAuth != "bearer")) ||
		(host.API == "" && (host.Forge != "" || host.APIAuth != "")) {
		return "", "", errors.New("forge github or gitlab and api_auth private-token or bearer (gitlab), both with an api")
	}
	return forge, host.APIAuth, nil
}

func plain(s string) bool {
	return len(s) <= 256 && strings.TrimSpace(s) == s && !strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '<' || r == '>' })
}

// resolve returns the upstream origin and the Authorization value, empty for anonymous hosts.
func (h *Hosts) resolve(workspace, host string) (*url.URL, string, error) {
	b, ok := h.lookup(workspace, host)
	if !ok {
		return nil, "", relay.ErrPolicy
	}
	if b.password == "" {
		return b.origin, "", nil
	}
	password, ok := secret(b.password)
	if !ok {
		return nil, "", relay.ErrUpstreamCredential
	}
	return b.origin, "Basic " + basic(b.username, password), nil
}

// secret rereads a password file, so external issuers can rotate it.
func secret(path string) (string, bool) {
	data, err := os.ReadFile(path)
	password := strings.TrimSpace(string(data))
	return password, err == nil && len(data) <= 4096 && password != "" && !strings.ContainsAny(password, "\r\n\x00")
}
