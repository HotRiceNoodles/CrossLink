package app

import (
	"os"
	"strings"
	"testing"
)

// Audit #18: the gateway's concurrency limiter must be wired with the
// per-key and per-organization caps from config, and only after Auth has
// identified the key. The wiring lives inline in FullSetup, so it is pinned
// here against app.go itself.
func TestGatewayConcurrencyLimit_CarriesTheTenantCaps(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("app.go")
	if err != nil {
		t.Fatalf("read app.go: %v", err)
	}
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")

	const want = "gwGroup.Use(middleware.TenantConcurrencyLimit(concurrencyLimit, cfg.Gateway.KeyConcurrencyLimit, cfg.Gateway.OrgConcurrencyLimit))"
	wired := strings.Index(src, want)
	if wired < 0 {
		t.Fatalf("the gateway chain no longer wires the tenant caps with TenantConcurrencyLimit; got:\n%s",
			linesWith(src, "ConcurrencyLimit("))
	}
	if auth := strings.Index(src, "gwGroup.Use(middleware.Auth("); auth < 0 || auth > wired {
		t.Errorf("the concurrency limiter must be registered after Auth: without the key in the context no tenant level can apply")
	}
}

func linesWith(src, needle string) string {
	var out []string
	for _, line := range strings.Split(src, "\n") {
		if strings.Contains(line, needle) {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return strings.Join(out, "\n")
}
