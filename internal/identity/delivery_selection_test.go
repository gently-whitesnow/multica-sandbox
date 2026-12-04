package identity

import (
	"context"
	"strings"
	"testing"
)

func TestMCPDeliveryUsesExplicitAdapterSelection(t *testing.T) {
	fixture := newTokenFixture(t)
	service, err := New(fixture.config(t), identityTestServer)
	if err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"https://tools.example/mcp", "https://new.example/mcp?project=one"} {
		if _, err = service.AcquireForMCP(context.Background(), Ref{identityTestServer, workspaceA, agentA}, nil, endpoint, ""); err != nil {
			t.Fatal("selected MCP requires no infrastructure URL list", err)
		}
	}
	for _, endpoint := range []string{"", "file:///tmp/mcp", "https://user:secret@tools.example/mcp", "https://tools.example/mcp#fragment", "https:///mcp"} {
		fixture.gotSecret = ""
		if _, err = service.AcquireForMCP(context.Background(), Ref{identityTestServer, workspaceA, agentA}, nil, endpoint, ""); err != ErrDenied || fixture.gotSecret != "" {
			t.Fatal("invalid MCP URL contacted issuer")
		}
	}
}

func TestMCPDeliveryRequestsOnlySelectedScope(t *testing.T) {
	fixture := newTokenFixture(t)
	config := fixture.config(t)
	config.AgentEnv = true
	config.Issuer.Audience = "tools"
	config.Bindings[0].Token = TokenRequest{Scopes: []string{"fixed"}, Resource: "https://tools.example.test"}
	service, err := New(config, identityTestServer)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	env := agentEnv{EnvClientID: "client-a", EnvClientSecret: "fixture-secret"}
	endpoint := "https://tools.example.test/mcp"

	for _, scope := range []string{"tool-a", "tool-b", ""} {
		if _, err := service.AcquireForMCP(ctx, ref(config), env, endpoint, scope); err != nil {
			t.Fatal(err)
		}
		if fixture.gotScope != scope || fixture.gotResource != "" {
			t.Fatal("agent env exchange did not preserve the single requested scope")
		}
	}
	for _, scope := range []string{"fixed", ""} {
		if _, err := service.AcquireForMCP(ctx, ref(config), nil, endpoint, scope); err != nil {
			t.Fatal(err)
		}
		if fixture.gotScope != "fixed" || fixture.gotResource != "https://tools.example.test" {
			t.Fatal("binding scope or resource was lost")
		}
	}
	fixture.gotSecret = ""
	if _, err := service.AcquireForMCP(ctx, ref(config), nil, endpoint, "different"); err != ErrDenied || fixture.gotSecret != "" {
		t.Fatal("conflicting scope reached the issuer")
	}

	config.Bindings[0].Token.Scopes = []string{"fixed", "extra"}
	service, err = New(config, identityTestServer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.AcquireForMCP(ctx, ref(config), nil, endpoint, "fixed"); err != ErrDenied || fixture.gotSecret != "" {
		t.Fatal("a single requested scope accepted a broader binding")
	}

	fixture.claims["aud"] = "unexpected-audience"
	if _, err := service.AcquireForMCP(ctx, ref(config), env, endpoint, "tool-a"); err != ErrDenied || fixture.gotScope != "tool-a" {
		t.Fatal("JWT audience was bypassed or the exchange retried without scope")
	}
}

func TestMCPRecipientPolicyRejectsOtherTuplesBeforeIssuance(t *testing.T) {
	fixture := newTokenFixture(t)
	config := fixture.config(t)
	config.AgentEnv = true
	target := "https://tools.example.test/mcp"
	config.MCPRecipients = []MCPRecipient{{WorkspaceID: workspaceA, AgentID: agentA, URL: target}}
	service, err := New(config, identityTestServer)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	env := agentEnv{EnvClientID: "client-a", EnvClientSecret: "fixture-secret"}
	ref := ref(config)
	for _, request := range []struct {
		ref Ref
		url string
	}{
		{Ref{identityTestServer, workspaceB, agentA}, target},
		{Ref{identityTestServer, workspaceA, agentB}, target},
		{Ref{"https://other.example.test", workspaceA, agentA}, target},
		{ref, "https://other.example.test/mcp"},
		{ref, "https://tools.example.test:443/mcp"},
		{ref, target + "/"},
		{ref, target + "?"},
		{ref, target + "?tenant=other"},
		{ref, target + "#other"},
	} {
		if _, err := service.AcquireForMCP(ctx, request.ref, env, request.url, "tool-a"); err != ErrDenied || fixture.gotSecret != "" {
			t.Fatal("a mismatched recipient reached the issuer")
		}
	}
	for range 2 {
		fixture.gotSecret = ""
		if _, err := service.AcquireForMCP(ctx, ref, env, target, "tool-a"); err != nil || fixture.gotSecret != "fixture-secret" || fixture.gotScope != "tool-a" {
			t.Fatal("approved recipient could not issue or renew its scoped token", err)
		}
	}

	config.MCPRecipients = []MCPRecipient{}
	service, err = New(config, identityTestServer)
	if err != nil || service.AllowsMCP(ref, target) {
		t.Fatal("empty policy did not deny managed MCP", err)
	}
	for _, invalid := range []MCPRecipient{
		{WorkspaceID: workspaceA, AgentID: "any", URL: target},
		{WorkspaceID: workspaceA, AgentID: agentA, URL: target + "?tenant=other"},
		{WorkspaceID: workspaceA, AgentID: agentA, URL: "file:///tmp/tools"},
	} {
		config.MCPRecipients = []MCPRecipient{invalid}
		if _, err = New(config, identityTestServer); err != ErrDenied {
			t.Fatal("accepted invalid recipient policy", err)
		}
	}
}

func TestMCPRecipientsRequireTheirOwnAudience(t *testing.T) {
	fixture := newTokenFixture(t)
	config := fixture.config(t)
	config.AgentEnv = true
	config.Issuer.Audience = "legacy"
	legacy := "https://legacy.example.test/mcp"
	second := "https://second.example.test/mcp"
	config.MCPRecipients = []MCPRecipient{
		{WorkspaceID: workspaceA, AgentID: agentA, URL: legacy},
		{WorkspaceID: workspaceA, AgentID: agentA, URL: second, Audience: "second"},
	}
	service, err := New(config, identityTestServer)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	identity := ref(config)
	env := agentEnv{EnvClientID: "client-a", EnvClientSecret: "fixture-secret"}
	for _, scope := range []string{"", "second-scope"} {
		for _, picked := range []struct{ url, audience, other string }{
			{legacy, "legacy", "second"},
			{second, "second", "legacy"},
		} {
			fixture.claims["aud"] = picked.other
			if _, err := service.AcquireForMCP(ctx, identity, env, picked.url, scope); err != ErrDenied {
				t.Fatal("accepted a token for a different recipient", err)
			}
			fixture.claims["aud"] = picked.audience
			if _, err := service.AcquireForMCP(ctx, identity, env, picked.url, scope); err != nil || fixture.gotScope != scope {
				t.Fatal("rejected expected audience or changed OAuth scope", err)
			}
		}
	}
	fixture.claims["aud"] = "second"
	if _, err := service.Acquire(ctx, identity, env); err != ErrDenied {
		t.Fatal("non-MCP issuance did not retain global audience", err)
	}
	config.MCPRecipients = append(config.MCPRecipients, MCPRecipient{
		WorkspaceID: workspaceA, AgentID: agentA, URL: second, Audience: "other",
	})
	if _, err := New(config, identityTestServer); err != ErrDenied {
		t.Fatal("duplicate tuple with different audience was accepted", err)
	}
}

func TestCanonicalScopeRoutesUseOneEnvironmentAndAudience(t *testing.T) {
	for _, route := range []struct{ template, target, other string }{
		{"http://stage.{scope}.services.example.test:8080/mcp", "http://stage.svc-metrics.services.example.test:8080/mcp", "http://prod.svc-metrics.services.example.test:8080/mcp"},
		{"http://prod.{scope}.services.example.test:8080/mcp", "http://prod.svc-metrics.services.example.test:8080/mcp", "http://stage.svc-metrics.services.example.test:8080/mcp"},
	} {
		fixture := newTokenFixture(t)
		config := fixture.config(t)
		config.AgentEnv = true
		config.AllowHTTP = true
		config.Issuer.Audience = "legacy"
		config.MCPScopeRoute = &MCPScopeRoute{ScopePrefix: "svc-", URLTemplate: route.template}
		service, err := New(config, identityTestServer)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		env := agentEnv{EnvClientID: "client-a", EnvClientSecret: "fixture-secret"}
		identity := ref(config)
		for _, bad := range []struct{ url, scope string }{
			{route.target, ""},
			{route.target, "svc-"},
			{route.target, "svc--metrics"},
			{route.target, "svc-Metrics"},
			{route.target, "svc-metrics.read"},
			{route.target, "svc-metrics extra"},
			{route.target, "svc-metrics:read"},
			{route.target, "svc-metrics-"},
			{route.other, "svc-metrics"},
			{strings.Replace(route.target, "http://", "https://", 1), "svc-metrics"},
			{strings.Replace(route.target, ":8080", ":08080", 1), "svc-metrics"},
			{strings.Replace(route.target, ":8080", ":80", 1), "svc-metrics"},
			{strings.Replace(route.target, "://", "://user@", 1), "svc-metrics"},
			{strings.Replace(route.target, "/mcp", "/%6dcp", 1), "svc-metrics"},
			{strings.Replace(route.target, "/mcp", "/MCP", 1), "svc-metrics"},
			{route.target + "/", "svc-metrics"},
			{route.target + "?", "svc-metrics"},
			{route.target + "?target=elsewhere", "svc-metrics"},
			{route.target + "#", "svc-metrics"},
		} {
			if service.AllowsScopedMCP(identity, bad.url, bad.scope) {
				t.Fatalf("relay accepted invalid route: %+v", bad)
			}
			if _, err := service.AcquireForMCP(ctx, identity, env, bad.url, bad.scope); err != ErrDenied || fixture.gotSecret != "" {
				t.Fatal("invalid route reached issuer", err)
			}
		}
		if service.AllowsMCP(identity, route.target) {
			t.Fatal("canonical mode cannot be checked without a scope")
		}
		for _, scope := range []string{"svc-metrics", "svc-database"} {
			target := strings.Replace(route.template, "{scope}", scope, 1)
			fixture.claims["aud"] = "legacy"
			if _, err := service.AcquireForMCP(ctx, identity, env, target, scope); err != ErrDenied {
				t.Fatal("accepted a token for the global audience", err)
			}
			fixture.claims["aud"] = scope
			for range 2 {
				if _, err := service.AcquireForMCP(ctx, identity, env, target, scope); err != nil || fixture.gotScope != scope {
					t.Fatal("initial or refreshed exchange did not retain the route scope", err)
				}
			}
			if !service.AllowsScopedMCP(identity, target, scope) {
				t.Fatal("failed to deliver to canonical route")
			}
		}
		fixture.claims["aud"] = "legacy"
		if _, err := service.Acquire(ctx, identity, env); err != nil {
			t.Fatal("general issuer audience was changed by the route", err)
		}
	}
}

func TestCanonicalScopeRouteConfigFailsClosed(t *testing.T) {
	fixture := newTokenFixture(t)
	config := fixture.config(t)
	for _, template := range []string{
		"https://edge.example.test/{scope}/mcp",
		"https://edge-{scope}.example.test/mcp",
		"https://{scope}.{scope}.example.test/mcp",
		"https://{scope}.example.test/mcp?x=1",
		"https://{scope}.example.test/mcp#",
		"https://user@{scope}.example.test/mcp",
		"https://{scope}.-example.test/mcp",
		"https://{scope}.example.test:99999/mcp",
	} {
		config.MCPScopeRoute = &MCPScopeRoute{ScopePrefix: "svc-", URLTemplate: template}
		if _, err := New(config, identityTestServer); err != ErrDenied {
			t.Fatal("invalid scope route accepted", template)
		}
	}
	config.MCPScopeRoute = &MCPScopeRoute{ScopePrefix: "svc-", URLTemplate: "https://{scope}.example.test/mcp"}
	config.MCPRecipients = []MCPRecipient{}
	if _, err := New(config, identityTestServer); err != ErrDenied {
		t.Fatal("mixed exact and canonical policy accepted")
	}
}
