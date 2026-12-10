package app

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Both endpoints that verify a password are oracles for anyone holding a
// session. Audit #24 bound the self-service one to 10 per minute per user; the
// admin one sat behind only the 300-per-minute group limiter. They share one
// key prefix, so a user gets one budget for both. The wiring lives inline in
// FullSetup, so it is pinned here against app.go itself.
func TestPasswordChangeRoutes_ShareOneLimiter(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("app.go")
	if err != nil {
		t.Fatalf("read app.go: %v", err)
	}
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")

	route := regexp.MustCompile(`(?:adminGroup|authGroup)\.POST\("(/(?:system/password|auth/change-forced-password))",(.*?)\)\n`)
	found := map[string]string{}
	for _, m := range route.FindAllStringSubmatch(src, -1) {
		found[m[1]] = m[2]
	}
	for _, path := range []string{"/system/password", "/auth/change-forced-password"} {
		wiring, ok := found[path]
		if !ok {
			t.Fatalf("%s route not found in app.go", path)
		}
		if !strings.Contains(wiring, `AdminRateLimit(rdb, 10, time.Minute, "pwd:")`) {
			t.Errorf("%s must verify passwords under the shared 10-per-minute budget, got: %s", path, wiring)
		}
	}
}
