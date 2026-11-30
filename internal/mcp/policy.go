package mcp

import (
	"context"
	"errors"
	"strings"
)

// ── JSON-RPC method policy (audit #8) ──
//
// The proxy used to forward every JSON-RPC method verbatim while permission
// rules, content guardrails and the audit log only looked at tools/call.
// resources/read, prompts/get and friends therefore returned upstream content
// to any valid API key unnoticed. The tool protocol is the default surface;
// anything else needs mcp.allowed_methods and is then treated like a tool
// call: authorized by method name, guardrail-checked and logged.

var defaultAllowedMethods = []string{MethodInitialize, MethodPing, MethodToolsList, MethodToolsCall}

// methodAllowed reports whether a JSON-RPC method may be proxied at all.
func (s *MCPService) methodAllowed(method string) bool {
	// Client→server notices carry no result and expect no response.
	if isNotification(method) {
		return true
	}
	allowed := s.cfg.AllowedMethods
	if len(allowed) == 0 {
		allowed = defaultAllowedMethods
	}
	for _, m := range allowed {
		if m == method {
			return true
		}
	}
	return false
}

func isNotification(method string) bool { return strings.HasPrefix(method, "notifications/") }

// isExtendedMethod reports whether a method goes through the permission
// rules, the content guardrail and the audit log under its own name: true
// for everything outside the core tool protocol (and for tools/call itself,
// which the handler guards by tool name).
func isExtendedMethod(method string) bool {
	if method == MethodToolsCall || method == MethodToolsList || method == MethodInitialize || method == MethodPing {
		return false
	}
	return !isNotification(method)
}

// isPermissionCheckedMethod reports whether a request is authorized against
// the server's rules before it is forwarded: tools/call by tool name,
// tools/list by principal alone (discovery is not usage — a rule that names
// the principal admits the listing, whatever tools it restricts), and every
// method enabled beyond the core tool protocol by its own name.
func isPermissionCheckedMethod(method string) bool {
	return method == MethodToolsCall || method == MethodToolsList || isExtendedMethod(method)
}

// isLeafCheckedMethod reports whether a result goes through the response
// guardrail as a bag of string leaves: every method enabled beyond the core
// tool protocol, plus tools/list (tool descriptions and schemas reach the
// client's model as tool definitions) and initialize (the server's
// instructions). tools/call has its own shape-aware path; ping has nothing
// to read.
func isLeafCheckedMethod(method string) bool {
	return isExtendedMethod(method) || method == MethodToolsList || method == MethodInitialize
}

// ── Permission ledger with ownership (audit #6) ──
//
// The three permission endpoints used the path server id (or the bare
// permission id) without checking that the server belongs to the caller's
// org, so a tenant role holding mcp:permission could read, add and delete
// rules on other tenants' servers.

// ErrPrincipalNotAccessible is returned when a rule names a principal that
// does not belong to the caller's org.
var ErrPrincipalNotAccessible = errors.New("principal not found or not accessible")

// ListPermissions lists the rules of a server the caller owns (0 = platform scope).
func (s *MCPService) ListPermissions(ctx context.Context, orgID, serverID int64) ([]MCPServerPermission, error) {
	if _, err := s.repo.GetByID(ctx, orgID, serverID); err != nil {
		return nil, err
	}
	return s.repo.ListPermissions(ctx, serverID)
}

// CreatePermission adds a rule to a server the caller owns, for a principal
// of the same org.
func (s *MCPService) CreatePermission(ctx context.Context, orgID int64, perm *MCPServerPermission) error {
	if _, err := s.repo.GetByID(ctx, orgID, perm.ServerID); err != nil {
		return err
	}
	if orgID != 0 {
		ok, err := s.repo.PrincipalBelongsToOrg(ctx, perm.PrincipalType, perm.PrincipalID, orgID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrPrincipalNotAccessible
		}
	}
	return s.repo.CreatePermission(ctx, perm)
}

// DeletePermission removes a rule from a server the caller owns. The path
// server id used to be decorative — the delete ran on the permission id alone.
func (s *MCPService) DeletePermission(ctx context.Context, orgID, permID int64) error {
	perm, err := s.repo.GetPermission(ctx, permID)
	if err != nil {
		return err
	}
	if _, err := s.repo.GetByID(ctx, orgID, perm.ServerID); err != nil {
		return err
	}
	return s.repo.DeletePermission(ctx, permID)
}
