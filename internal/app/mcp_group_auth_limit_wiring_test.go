package app

import (
	"os"
	"strings"
	"testing"
)

// Review H1: the MCP entry records auth failures into the per-IP counter, so
// its route group must sit behind the same lock as the gateway groups, ahead
// of the entry's own auth middleware. The wiring lives inline in FullSetup,
// so it is pinned here against app.go itself.
func TestMCPGroup_CarriesTheAuthFailureLimit(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("app.go")
	if err != nil {
		t.Fatalf("read app.go: %v", err)
	}
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")

	limit := strings.Index(src, `mcpGroup.Use(middleware.AuthFailureLimit(rdb, 20, 15*time.Minute, ""))`)
	if limit < 0 {
		t.Fatalf("app.go must put the MCP group behind the auth-failure lock: mcpGroup.Use(middleware.AuthFailureLimit(rdb, 20, 15*time.Minute, \"\"))")
	}
	entry := strings.Index(src, "ext.ExtraMCPRoutes(mcpGroup, ext)")
	if entry < 0 {
		t.Fatalf("app.go must hand the MCP group to the entry: ext.ExtraMCPRoutes(mcpGroup, ext)")
	}
	if limit > entry {
		t.Errorf("the auth-failure lock must be mounted before the entry adds mcp.MCPAuth")
	}
}
