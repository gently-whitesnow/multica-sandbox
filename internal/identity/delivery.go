package identity

import (
	"context"
	"net/url"
	"regexp"
)

// OAuth 2.0 scope-token (RFC 6749, section 3.3), bounded like binding scopes.
var mcpScopePattern = regexp.MustCompile(`^[\x21\x23-\x5b\x5d-\x7e]{1,256}$`)

// ValidMCPScope reports whether a server entry specifies one explicit OAuth scope.
func ValidMCPScope(scope string) bool { return mcpScopePattern.MatchString(scope) }

func (s *Service) configureMCPRecipients(entries []MCPRecipient) error {
	if entries == nil {
		return nil
	}
	s.mcpRecipients = make(map[MCPRecipient]struct{}, len(entries))
	for _, entry := range entries {
		ref := Ref{Server: s.server, WorkspaceID: entry.WorkspaceID, AgentID: entry.AgentID}
		if !validRef(ref, s.server) || !endpoint(entry.URL, s.allowHTTP) {
			return ErrDenied
		}
		if _, duplicate := s.mcpRecipients[entry]; duplicate {
			return ErrDenied
		}
		s.mcpRecipients[entry] = struct{}{}
	}
	return nil
}

// AllowsMCP checks the exact destination before token issuance or relay delivery.
func (s *Service) AllowsMCP(ref Ref, selectedURL string) bool {
	if !validRef(ref, s.server) {
		return false
	}
	u, err := url.Parse(selectedURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" || (u.Scheme != "https" && (!s.allowHTTP || u.Scheme != "http")) {
		return false
	}
	if s.mcpRecipients == nil {
		return true
	}
	_, allowed := s.mcpRecipients[MCPRecipient{WorkspaceID: ref.WorkspaceID, AgentID: ref.AgentID, URL: selectedURL}]
	return allowed
}

// AcquireForMCP obtains identity only after the adapter recognizes an explicit
// IAM header in trusted Multica configuration and the recipient is allowed.
func (s *Service) AcquireForMCP(ctx context.Context, r Ref, env Env, selectedURL, scope string) (AccessToken, error) {
	if !s.AllowsMCP(r, selectedURL) {
		return AccessToken{}, ErrDenied
	}
	if scope == "" {
		return s.Acquire(ctx, r, env)
	}
	if !ValidMCPScope(scope) {
		return AccessToken{}, ErrDenied
	}
	c, err := s.Resolve(ctx, r, env)
	if err != nil {
		return AccessToken{}, ErrDenied
	}
	if c.fromAgentEnv {
		c.request.Scopes = []string{scope}
	} else if len(c.request.Scopes) != 1 || c.request.Scopes[0] != scope {
		// A trusted binding owns its request. A selected MCP cannot add, replace
		// or narrow its fixed scopes, or discard its resource parameter.
		return AccessToken{}, ErrDenied
	}
	return s.issuer.issue(ctx, c)
}
