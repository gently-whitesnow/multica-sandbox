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
