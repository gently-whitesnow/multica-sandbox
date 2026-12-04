package identity

import (
	"context"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// OAuth 2.0 scope-token (RFC 6749, section 3.3), bounded like binding scopes.
var mcpScopePattern = regexp.MustCompile(`^[\x21\x23-\x5b\x5d-\x7e]{1,256}$`)

// ValidMCPScope reports whether a server entry specifies one explicit OAuth scope.
func ValidMCPScope(scope string) bool { return mcpScopePattern.MatchString(scope) }

type mcpRecipientKey struct {
	workspaceID string
	agentID     string
	url         string
}

const mcpScopeMarker = "{scope}"

var (
	// The placeholder occupies a full DNS label. Neither URL data nor the OAuth
	// scope can introduce a suffix, port, userinfo, redirect or query parameter.
	dnsLabelPattern         = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	mcpScopePrefixPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,59}-$`)
	mcpRouteTemplatePattern = regexp.MustCompile(`^https?://(?:[a-z0-9-]+\.)*\{scope\}(?:\.[a-z0-9-]+)+(?::[1-9][0-9]{0,4})?/mcp$`)
)

func (s *Service) configureMCP(entries []MCPRecipient, route *MCPScopeRoute) error {
	if route == nil {
		return s.configureMCPRecipients(entries)
	}
	if entries != nil || !mcpScopePrefixPattern.MatchString(route.ScopePrefix) ||
		len(route.URLTemplate) > 300 || !mcpRouteTemplatePattern.MatchString(route.URLTemplate) {
		return ErrDenied
	}
	sampleURL := strings.Replace(route.URLTemplate, mcpScopeMarker, strings.Repeat("x", 63), 1)
	if !endpoint(sampleURL, s.allowHTTP) {
		return ErrDenied
	}
	u, err := url.Parse(sampleURL)
	if err != nil || len(u.Hostname()) > 253 {
		return ErrDenied
	}
	for _, label := range strings.Split(u.Hostname(), ".") {
		if !dnsLabelPattern.MatchString(label) {
			return ErrDenied
		}
	}
	if port := u.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number > 65535 {
			return ErrDenied
		}
	}
	policy := *route
	s.mcpScopeRoute = &policy
	return nil
}

func (s *Service) configureMCPRecipients(entries []MCPRecipient) error {
	if entries == nil {
		return nil
	}
	s.mcpRecipients = make(map[mcpRecipientKey]string, len(entries))
	for _, entry := range entries {
		ref := Ref{Server: s.server, WorkspaceID: entry.WorkspaceID, AgentID: entry.AgentID}
		if !validRef(ref, s.server) || !endpoint(entry.URL, s.allowHTTP) ||
			entry.Audience != "" && !text(entry.Audience, 256) {
			return ErrDenied
		}
		key := mcpRecipientKey{entry.WorkspaceID, entry.AgentID, entry.URL}
		if _, duplicate := s.mcpRecipients[key]; duplicate {
			return ErrDenied
		}
		audience := entry.Audience
		if audience == "" {
			audience = s.issuer.config.Audience
		}
		s.mcpRecipients[key] = audience
	}
	return nil
}

// AllowsMCP checks the exact destination before token issuance or relay delivery.
func (s *Service) AllowsMCP(ref Ref, selectedURL string) bool {
	return s.AllowsScopedMCP(ref, selectedURL, "")
}

// AllowsScopedMCP checks the exact selected scope and destination for relay delivery.
func (s *Service) AllowsScopedMCP(ref Ref, selectedURL, scope string) bool {
	_, allowed := s.mcpAudience(ref, selectedURL, scope)
	return allowed
}

func (s *Service) mcpAudience(ref Ref, selectedURL, scope string) (string, bool) {
	if !validRef(ref, s.server) {
		return "", false
	}
	if route := s.mcpScopeRoute; route != nil {
		service, prefixed := strings.CutPrefix(scope, route.ScopePrefix)
		if !prefixed || len(scope) > 63 || !dnsLabelPattern.MatchString(service) ||
			selectedURL != strings.Replace(route.URLTemplate, mcpScopeMarker, scope, 1) {
			return "", false
		}
		return scope, true
	}
	u, err := url.Parse(selectedURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" || (u.Scheme != "https" && (!s.allowHTTP || u.Scheme != "http")) {
		return "", false
	}
	if s.mcpRecipients == nil {
		return s.issuer.config.Audience, true
	}
	audience, allowed := s.mcpRecipients[mcpRecipientKey{ref.WorkspaceID, ref.AgentID, selectedURL}]
	return audience, allowed
}

// AcquireForMCP obtains identity only after the adapter recognizes an explicit
// IAM header in trusted Multica configuration and the recipient is allowed.
func (s *Service) AcquireForMCP(ctx context.Context, r Ref, env Env, selectedURL, scope string) (AccessToken, error) {
	audience, allowed := s.mcpAudience(r, selectedURL, scope)
	if !allowed || scope != "" && !ValidMCPScope(scope) {
		return AccessToken{}, ErrDenied
	}
	c, err := s.Resolve(ctx, r, env)
	if err != nil {
		return AccessToken{}, ErrDenied
	}
	if scope == "" {
		return s.issuer.issueForAudience(ctx, c, audience)
	}
	if c.fromAgentEnv {
		c.request.Scopes = []string{scope}
	} else if len(c.request.Scopes) != 1 || c.request.Scopes[0] != scope {
		// A trusted binding owns its request. A selected MCP cannot add, replace
		// or narrow its fixed scopes, or discard its resource parameter.
		return AccessToken{}, ErrDenied
	}
	return s.issuer.issueForAudience(ctx, c, audience)
}
