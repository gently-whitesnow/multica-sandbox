package identity

import (
	"context"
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
