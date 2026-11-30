package app

import (
	"os"
	"strings"
	"testing"
)

// Audit #27: /v1/templates narrows its listing by the caller's org_id, which
// only OrgResolve derives from the API key (Auth never writes it). The
// usageGroup therefore must resolve the org after auth and before any route —
// pinned here because FullSetup wires the group inline.
func TestUsageGroup_ResolvesOrgAfterAuthBeforeRoutes(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("app.go")
	if err != nil {
		t.Fatalf("read app.go: %v", err)
	}
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")
	start := strings.Index(src, `usageGroup := r.Group("/")`)
	if start < 0 {
		t.Fatal("usage group declaration not found in app.go")
	}
	end := strings.Index(src[start:], "// MCP gateway route extension point")
	if end < 0 {
		t.Fatal("end of the usage group wiring not found in app.go")
	}
	block := src[start : start+end]

	auth := strings.Index(block, "usageGroup.Use(middleware.Auth(")
	org := strings.Index(block, "usageGroup.Use(middleware.OrgResolve())")
	firstRoute := strings.Index(block, `usageGroup.GET(`)
	if auth < 0 || org < 0 || firstRoute < 0 {
		t.Fatalf("usageGroup wiring incomplete: auth=%d orgResolve=%d firstRoute=%d", auth, org, firstRoute)
	}
	if !(auth < org && org < firstRoute) {
		t.Errorf("usageGroup must run OrgResolve after Auth and before its routes (audit #27): auth=%d orgResolve=%d firstRoute=%d",
			auth, org, firstRoute)
	}
}
