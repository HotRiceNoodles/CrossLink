package app

// The gateway chain's middleware ORDER is a security control, not just wiring
// (audits #5 / #22): auth must reject a request before its body is buffered
// or a concurrency slot is taken, and template assembly must never answer an
// unauthenticated caller. FullSetup wires the chain inline, so the order is
// pinned here against app.go itself — reordering it fails this test. The
// behavioural side (unauthenticated request never reaches the body read) is
// covered by internal/middleware/gateway_chain_order_test.go.

import (
	"os"
	"strings"
	"testing"
)

// gatewayChainSource returns the gwGroup wiring: from the group declaration up
// to the block that registers the routes.
func gatewayChainSource(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("app.go")
	if err != nil {
		t.Fatalf("read app.go: %v", err)
	}
	src := strings.ReplaceAll(string(raw), "\r\n", "\n") // checkout line endings must not matter
	start := strings.Index(src, `gwGroup := r.Group("/")`)
	if start < 0 {
		t.Fatal("gateway group declaration not found in app.go")
	}
	end := strings.Index(src[start:], "\n\t{\n")
	if end < 0 {
		t.Fatal("end of the gateway middleware chain not found in app.go")
	}
	return src[start : start+end]
}

func TestGatewayChain_MiddlewareOrder(t *testing.T) {
	t.Parallel()
	chain := gatewayChainSource(t)

	// Registration calls in the order a request must meet them. Each one must
	// be present and must come after the one before it.
	ordered := []string{
		"gwGroup.Use(dm.Middleware())",
		"gwGroup.Use(middleware.BillingIntegrityGate())",
		"gwGroup.Use(middleware.APIVersion(",
		"gwGroup.Use(middleware.UsageLog(",
		"gwGroup.Use(middleware.AuthFailureLimit(",
		"gwGroup.Use(middleware.Auth(",
		"gwGroup.Use(middleware.AttributionResolve(",
		"gwGroup.Use(middleware.TenantConcurrencyLimit(",
		"gwGroup.Use(middleware.ReadBodyWithBudget(",
		"gwGroup.Use(middleware.ContextAssembler(",
		"gwGroup.Use(middleware.UpstreamRequestIDTap())",
		"gwGroup.Use(debug.Middleware(",
		"gwGroup.Use(middleware.RequireModel())",
		"gwGroup.Use(middleware.OrgResolve())",
		"gwGroup.Use(middleware.GuardrailsRequest(",
		"gwGroup.Use(middleware.RateLimitFromProvider(",
		"gwGroup.Use(middleware.BudgetCheck(",
		// The budget settle wraps the limiter: a request the limiter refuses
		// gets its reserved call handed back (ReportBudgetUsage refunds an
		// aborted chain). After the limiter it never ran for such a request.
		"gwGroup.Use(middleware.ReportBudgetUsage(",
		"gwGroup.Use(middleware.TPMLimitFromProvider(",
		"gwGroup.Use(middleware.ReportTokens(",
		"gwGroup.Use(middleware.UnknownParams(",
		"gwGroup.Use(middleware.Admission())",
		"gwGroup.Use(middleware.Cache(",
	}
	last := -1
	for _, call := range ordered {
		i := strings.Index(chain, call)
		if i < 0 {
			t.Errorf("the gateway chain no longer registers %s — update app.go or this test deliberately", call)
			continue
		}
		if i < last {
			t.Errorf("%s must stay after the middleware that precedes it in the gateway chain (audit #5/#22 ordering)", call)
		}
		last = i
	}

	// Spell out the two audited invariants so a failure names the reason.
	auth := strings.Index(chain, "gwGroup.Use(middleware.Auth(")
	if auth < 0 {
		t.Fatal("Auth is not registered on the gateway chain")
	}
	for _, call := range []string{
		"gwGroup.Use(middleware.AttributionResolve(",
		"gwGroup.Use(middleware.TenantConcurrencyLimit(",
		"gwGroup.Use(middleware.ReadBodyWithBudget(",
		"gwGroup.Use(middleware.ContextAssembler(",
		"gwGroup.Use(middleware.UpstreamRequestIDTap())",
		"gwGroup.Use(debug.Middleware(",
	} {
		if i := strings.Index(chain, call); i >= 0 && i < auth {
			t.Errorf("%s is registered before Auth, so it runs for unauthenticated requests (audit #5/#22)", call)
		}
	}
}
