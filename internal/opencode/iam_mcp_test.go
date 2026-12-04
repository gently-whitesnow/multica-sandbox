package opencode

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/identity"
	"github.com/gently-whitesnow/multica-sandbox/internal/multica"
	"github.com/gently-whitesnow/multica-sandbox/internal/relay"
)

func TestIAMHeaderRequiresExactLiteralAuthorization(t *testing.T) {
	for _, headers := range []map[string]string{
		{"Authorization": "Bearer {iam:access_token} extra"},
		{"Authorization": "Bearer {iam:refresh_token}"},
		{"Authorization": "{iam:access_token}"},
		{"Authorization": "Bearer {IAM:access_token}"},
		{"X-Token": "Bearer {iam:access_token}"},
	} {
		if _, err := selectMCP("docs", mcpConnection{URL: "https://tools.example/mcp", Headers: headers}); err == nil {
			t.Fatal("invalid IAM template accepted")
		}
	}
	connection, err := selectMCP("docs", mcpConnection{URL: "https://tools.example/mcp", Headers: map[string]string{"authorization": IAMAuthorization, "X-Account": "selected"}})
	if err != nil || !connection.identity || connection.headers["Authorization"] != "" || connection.headers["X-Account"] != "selected" {
		t.Fatal("literal IAM not consumed alongside ordinary headers")
	}
}

func TestHeaderEnvironmentCannotRequestIAMOrRevealBootstrapCredentials(t *testing.T) {
	for _, tc := range []struct{ template, value string }{
		{"Bearer {env:TOKEN}", IAMAuthorization},
		{"{env:IAM_CLIENT_ID}", "bootstrap-client"},
		{"{env:IAM_CLIENT_SECRET}", "bootstrap-secret"},
	} {
		var env multica.SecretEnv
		_ = json.Unmarshal([]byte(`{"TOKEN":"Bearer {iam:access_token}","IAM_CLIENT_ID":"bootstrap-client","IAM_CLIENT_SECRET":"bootstrap-secret"}`), &env)
		connection := map[string]Remote{"docs": {URL: "https://tools.example/mcp", headers: map[string]string{"Authorization": tc.template}}}
		if _, err := resolveRemoteHeaders(connection, env); err == nil || strings.Contains(err.Error(), tc.value) && tc.value != "Bearer {iam:access_token}" {
			t.Fatal("header ENV selected IAM or exposed its bootstrap credential")
		}
	}
}

func TestIAMRelayUsesRotatingTokenAndAdditionalHeadersThroughProxy(t *testing.T) {
	seen := make(chan string, 4)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.URL.String() + " " + r.Header.Get("Authorization") + " " + r.Header.Get("X-Account")
		_, _ = io.WriteString(w, `{"result":{}}`)
	}))
	defer proxy.Close()
	proxyURL, _ := ParseMCPPublicProxy(proxy.URL)
	connection, err := selectMCP("docs", mcpConnection{URL: "http://private.invalid/mcp?tenant=chosen", Headers: map[string]string{"Authorization": IAMAuthorization, "X-Account": "selected"}})
	if err != nil {
		t.Fatal(err)
	}
	a := &Adapter{Issuer: &stubIssuer{}, MCPPublicProxy: proxyURL}
	connections := map[string]Remote{"docs": connection}
	anonymous, public, err := a.mcpModes(connections)
	if err != nil {
		t.Fatal(err)
	}
	r := &running{adapter: a, task: safeTask(), connections: connections, anonymous: anonymous, public: public, tokens: map[string]identity.AccessToken{}}
	m := NewMCPRelay()
	opaque, err := m.issue(r)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := relay.New(m, relay.Policy{Allow: MCPRelayPath, Limit: 1 << 20, Reserved: MCPReservedHeaders})
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(handler)
	defer front.Close()
	for _, value := range []string{"jwt-one", "jwt-two"} {
		r.mu.Lock()
		r.tokens["docs"] = identity.NewAccessToken(value, time.Now().Add(time.Minute))
		r.mu.Unlock()
		response := mcpRequest(t, "POST", front.URL+"/docs?tenant=caller", opaque)
		response.Body.Close()
		if response.StatusCode != 200 || <-seen != "http://private.invalid/mcp?tenant=chosen Bearer "+value+" selected" {
			t.Fatal("IAM/additional headers/query or deployment proxy changed")
		}
	}
	r.mu.Lock()
	r.tokens["docs"] = identity.NewAccessToken("expired", time.Now())
	r.mu.Unlock()
	response := mcpRequest(t, "POST", front.URL+"/docs", opaque)
	response.Body.Close()
	if response.StatusCode != http.StatusBadGateway || len(seen) != 0 {
		t.Fatal("expired IAM fell back to anonymous/static authorization")
	}
}

func TestIAMScopeRequiresManagedHeaderAndOneScope(t *testing.T) {
	base := mcpConnection{URL: "https://tools.example.test/mcp", Headers: map[string]string{"Authorization": IAMAuthorization}}
	for _, bad := range []string{`null`, `{"scope":null}`, `{"scope":"a b"}`, `{"scope":"a\tb"}`, `{"scope":["a"]}`, `{"scope":"a","audience":"b"}`} {
		base.IAM = json.RawMessage(bad)
		if _, err := selectMCP("tools", base); err == nil {
			t.Fatalf("accepted invalid iam object: %s", bad)
		}
	}
	for _, raw := range []string{`{}`, `{"scope":""}`} {
		base.IAM = json.RawMessage(raw)
		connection, err := selectMCP("tools", base)
		if err != nil || !connection.identity || connection.iamScope != "" {
			t.Fatal("empty scope did not preserve the legacy IAM request")
		}
	}
	base.IAM = json.RawMessage(`{"scope":"tools:read"}`)
	for _, headers := range []map[string]string{nil, {"Authorization": "Bearer static"}, {"Authorization": "Bearer {env:TOKEN}"}} {
		base.Headers = headers
		if _, err := selectMCP("tools", base); err == nil {
			t.Fatal("iam scope accepted without literal authorization")
		}
	}
}

type scopedTestIssuer struct {
	calls map[string][]string
	deny  bool
}

func (s scopedTestIssuer) AcquireForMCP(_ context.Context, _ identity.Ref, _ identity.Env, url, scope string) (identity.AccessToken, error) {
	s.calls[url] = append(s.calls[url], scope)
	if s.deny {
		return identity.AccessToken{}, identity.ErrDenied
	}
	return identity.NewAccessToken(scope+"-bearer", time.Now().Add(time.Minute)), nil
}

func TestIAMScopeStaysWithSelectedEndpointOnRefresh(t *testing.T) {
	task := safeTask()
	task.Agent.MCPConfig = json.RawMessage(`{"mcpServers":{
		"first":{"url":"https://first.example.test/mcp?tenant=chosen","headers":{"Authorization":"Bearer {iam:access_token}"},"iam":{"scope":"first"}},
		"second":{"url":"https://second.example.test/rpc","headers":{"Authorization":"Bearer {iam:access_token}"},"iam":{"scope":"second"}},
		"legacy":{"url":"https://legacy.example.test/mcp","headers":{"Authorization":"Bearer {iam:access_token}"}}
	}}`)
	connections, err := Select(task)
	if err != nil {
		t.Fatal(err)
	}
	issuer := scopedTestIssuer{calls: map[string][]string{}}
	r := &running{
		adapter: &Adapter{Issuer: issuer, Status: stubStatus{}}, task: task,
		connections: connections, tokens: map[string]identity.AccessToken{},
	}
	if err := r.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for name := range connections {
		r.tokens[name] = identity.NewAccessToken("expired", time.Now().Add(-time.Second))
	}
	if err := r.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []struct{ name, url, scope string }{
		{"first", "https://first.example.test/mcp?tenant=chosen", "first"},
		{"second", "https://second.example.test/rpc", "second"},
		{"legacy", "https://legacy.example.test/mcp", ""},
	} {
		if calls := issuer.calls[expected.url]; len(calls) != 2 || calls[0] != expected.scope || calls[1] != expected.scope {
			t.Fatalf("initial issue and refresh did not use the scope for %s", expected.name)
		}
		target, err := r.mcpUpstream(expected.name)
		if err != nil {
			t.Fatal(err)
		}
		target.origin.Path = target.path
		if target.origin.String() != expected.url || target.bearer != expected.scope+"-bearer" {
			t.Fatalf("relay did not retain the exact recipient for %s", expected.name)
		}
	}

	// A replacement claim contains the whole replacement entry. Reusing the name
	// must not inherit the other URL's scope.
	task.Agent.MCPConfig = json.RawMessage(`{"mcp":{"first":{"url":"https://replacement.example.test/mcp","headers":{"Authorization":"Bearer {iam:access_token}"}}}}`)
	connections, err = Select(task)
	if err != nil || connections["first"].URL != "https://replacement.example.test/mcp" || connections["first"].iamScope != "" {
		t.Fatal("a replacement entry inherited the previous URL or scope")
	}

	issuer.deny = true
	r.adapter.Issuer = issuer
	r.connections = map[string]Remote{"first": r.connections["first"]}
	delete(r.tokens, "first")
	if err := r.refresh(context.Background()); err == nil {
		t.Fatal("issuer refusal did not fail closed")
	}
	if calls := issuer.calls["https://first.example.test/mcp?tenant=chosen"]; len(calls) != 3 || calls[2] != "first" {
		t.Fatal("issuer refusal retried or dropped the selected scope")
	}
}

func TestManagedRecipientPolicyIsCheckedAtDelivery(t *testing.T) {
	const (
		server   = "https://tasks.example.test"
		target   = "https://tools.example.test/mcp"
		unlisted = "https://other.example.test/mcp"
	)
	task := safeTask()
	service, err := identity.New(identity.Config{
		Version: 1, AgentEnv: true,
		Issuer: identity.IssuerConfig{
			URL: "https://issuer.example.test", TokenURL: "https://issuer.example.test/token",
			JWKSURL: "https://issuer.example.test/keys",
		},
		MCPRecipients: []identity.MCPRecipient{{WorkspaceID: task.WorkspaceID, AgentID: task.AgentID, URL: target}},
	}, server)
	if err != nil {
		t.Fatal(err)
	}
	r := &running{
		adapter: &Adapter{Server: server, Issuer: service}, task: task,
		connections: map[string]Remote{
			"allowed":   {URL: target, identity: true},
			"unlisted":  {URL: unlisted, identity: true},
			"anonymous": {URL: unlisted},
			"static":    {URL: unlisted, headers: map[string]string{"Authorization": "Bearer static"}},
		},
		anonymous: map[string]bool{"anonymous": true, "static": true},
		tokens: map[string]identity.AccessToken{
			"allowed":  identity.NewAccessToken("fixture", time.Now().Add(time.Minute)),
			"unlisted": identity.NewAccessToken("fixture", time.Now().Add(time.Minute)),
		},
	}
	if allowed, err := r.mcpUpstream("allowed"); err != nil || allowed.bearer != "fixture" {
		t.Fatal("approved callback did not acquire the existing bearer", err)
	}
	if _, err := r.mcpUpstream("unlisted"); err != relay.ErrPolicy {
		t.Fatal("relay allowed a cached bearer for an unlisted endpoint", err)
	}
	if entry, err := r.mcpUpstream("anonymous"); err != nil || entry.bearer != "" {
		t.Fatal("anonymous route changed", err)
	}
	if entry, err := r.mcpUpstream("static"); err != nil || entry.header.Get("Authorization") != "Bearer static" || entry.bearer != "" {
		t.Fatal("static route changed", err)
	}
	r.task.AgentID = "99999999-9999-9999-9999-999999999999"
	if _, err := r.mcpUpstream("allowed"); err != relay.ErrPolicy {
		t.Fatal("relay allowed a cached bearer for an unlisted agent", err)
	}
}

func TestCanonicalScopeRelayRejectsMismatchedScopeAndWithholdsRedirect(t *testing.T) {
	const (
		server = "https://tasks.example.test"
		target = "http://stage.svc-metrics.tools.example.test:8080/mcp"
		bearer = "fixture-canonical-bearer"
	)
	requests := make(chan string, 4)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.String() + " " + r.Header.Get("Authorization")
		w.Header().Set("Location", "http://stage.svc-database.tools.example.test:8080/mcp")
		w.WriteHeader(http.StatusTemporaryRedirect)
		_, _ = io.WriteString(w, "redirect body must be withheld")
	}))
	defer proxy.Close()
	proxyURL, err := ParseMCPPublicProxy(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	task := safeTask()
	service, err := identity.New(identity.Config{
		Version: 1, AgentEnv: true, AllowHTTP: true,
		Issuer: identity.IssuerConfig{
			URL: "https://issuer.example.test", TokenURL: "https://issuer.example.test/token",
			JWKSURL: "https://issuer.example.test/keys",
		},
		MCPScopeRoute: &identity.MCPScopeRoute{
			ScopePrefix: "svc-", URLTemplate: "http://stage.{scope}.tools.example.test:8080/mcp",
		},
	}, server)
	if err != nil {
		t.Fatal(err)
	}
	a := &Adapter{Server: server, Issuer: service, MCPPublicProxy: proxyURL, Status: stubStatus{}}
	connections := map[string]Remote{
		"bound": {URL: target, identity: true, iamScope: "svc-metrics"},
		"wrong": {URL: target, identity: true, iamScope: "svc-database"},
	}
	anonymous, public, err := a.mcpModes(connections)
	if err != nil {
		t.Fatal(err)
	}
	token := identity.NewAccessToken(bearer, time.Now().Add(time.Minute))
	r := &running{
		adapter: a, task: task, connections: connections, anonymous: anonymous, public: public,
		tokens: map[string]identity.AccessToken{"bound": token, "wrong": token},
	}
	m := NewMCPRelay()
	opaque, err := m.issue(r)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := relay.New(m, relay.Policy{Allow: MCPRelayPath, Limit: 1 << 20, Reserved: MCPReservedHeaders})
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(handler)
	defer front.Close()

	rejected := mcpRequest(t, "POST", front.URL+"/wrong", opaque)
	rejected.Body.Close()
	if rejected.StatusCode < 400 || len(requests) != 0 {
		t.Fatal("a cached bearer escaped on a mismatched scope")
	}

	response := mcpRequest(t, "POST", front.URL+"/bound?tenant=caller", opaque)
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusBadGateway || response.Header.Get("Location") != "" ||
		strings.Contains(string(body), bearer) || strings.Contains(string(body), "redirect body") {
		t.Fatal("upstream redirect or credentials reached the caller")
	}
	if len(requests) != 1 || <-requests != target+" Bearer "+bearer {
		t.Fatal("authorization was forwarded outside the exact canonical path")
	}
}
