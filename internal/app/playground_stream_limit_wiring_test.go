package app

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Audit #19: the two streaming Playground routes hold their request for the
// whole response, so both must sit behind one shared per-user in-flight cap.
// The wiring lives inline in FullSetup, so it is pinned here against app.go
// itself.
func TestPlaygroundStreamingRoutes_CarryTheUserStreamLimit(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("app.go")
	if err != nil {
		t.Fatalf("read app.go: %v", err)
	}
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")

	if !strings.Contains(src, "pgStreamLimit := middleware.UserConcurrencyLimit(middleware.PlaygroundUserStreamLimit)") {
		t.Errorf("app.go must define one shared per-user stream cap: pgStreamLimit := middleware.UserConcurrencyLimit(middleware.PlaygroundUserStreamLimit)")
	}

	route := regexp.MustCompile(`pg\.POST\("(/(?:stream|responses))",(.*?)\)\n`)
	found := map[string]string{}
	for _, m := range route.FindAllStringSubmatch(src, -1) {
		found[m[1]] = m[2]
	}
	for _, path := range []string{"/stream", "/responses"} {
		handlers, ok := found[path]
		if !ok {
			t.Fatalf("playground %s route not found in app.go", path)
		}
		if !strings.Contains(handlers, `middleware.RequireAction(permCache, "playground:use"), pgStreamLimit, playgroundHandler.`) {
			t.Errorf("%s must check the permission, then apply the shared per-user stream cap, got: %s", path, handlers)
		}
	}
}
