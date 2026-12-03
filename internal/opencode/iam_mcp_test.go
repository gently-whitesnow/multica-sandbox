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
