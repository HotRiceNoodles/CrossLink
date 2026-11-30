package app

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Audit #16: RequireRoute is the ONLY enforcement point for an API key's
// allowed_routes, and it is attached route by route. /v1/videos* shipped
// without it, so a key restricted to a single protocol could still use the
// other. Every gateway route registered in app.go must therefore carry a
// RequireRoute, or be exempted below with a reason.
func TestGatewayCoreRoutes_AreRouteScoped(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("app.go")
	if err != nil {
		t.Fatalf("read app.go: %v", err)
	}
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")
	group := strings.Index(src, `gwGroup := r.Group("/")`)
	if group < 0 {
		t.Fatal("gateway group declaration not found in app.go")
	}
	open := strings.Index(src[group:], "\n\t{\n")
	end := strings.Index(src[group:], `usageGroup := r.Group("/")`)
	if open < 0 || end < 0 || end <= open {
		t.Fatal("gateway route block not found in app.go")
	}
	routes := src[group+open : group+end]

	exempt := map[string]string{
		"/v1/models": "metadata listing; narrowed by allowed_models inside the handler",
	}

	routeLine := regexp.MustCompile(`gwGroup\.(GET|POST|PUT|DELETE|PATCH)\("([^"]+)",\s*(.*)\)`)
	matches := routeLine.FindAllStringSubmatch(routes, -1)
	if len(matches) < 2 {
		t.Fatalf("found %d gateway routes in app.go, expected the chat routes at least", len(matches))
	}
	scoped := 0
	for _, m := range matches {
		method, path, args := m[1], m[2], m[3]
		if strings.Contains(args, "middleware.RequireRoute(") {
			scoped++
			continue
		}
		if _, ok := exempt[path]; ok {
			continue
		}
		t.Errorf("%s %s has no RequireRoute, so an API key's allowed_routes does not apply to it (audit #16) — add one, or exempt it here with a reason",
			method, path)
	}
	if scoped == 0 {
		t.Error("no gateway route carries RequireRoute")
	}
	for path := range exempt {
		if !strings.Contains(routes, `"`+path+`"`) {
			t.Errorf("stale exemption: %s is no longer registered as a gateway route", path)
		}
	}
}
