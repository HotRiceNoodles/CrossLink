package app

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Audit #4: the public captcha-issue route used the same limiter as login —
// one counter key per IP, cleared on any 200 — so a captcha-issue call reset
// the failed-login counter. The wiring lives inline in FullSetup, so it is
// pinned here against app.go itself.
func TestLoginAndCaptchaRoutes_DoNotShareALimiter(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("app.go")
	if err != nil {
		t.Fatalf("read app.go: %v", err)
	}
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")

	route := regexp.MustCompile(`r\.(GET|POST)\("(/admin/api/auth/(?:login|captcha/issue))",(.*?)\)\n`)
	found := map[string]string{}
	for _, m := range route.FindAllStringSubmatch(src, -1) {
		found[m[2]] = m[3]
	}
	captcha, ok := found["/admin/api/auth/captcha/issue"]
	if !ok {
		t.Fatal("captcha/issue route not found in app.go")
	}
	if strings.Contains(captcha, "LoginRateLimit(") {
		t.Errorf("captcha/issue must not use LoginRateLimit: it answers 200 and that limiter clears its counter on 200, which resets the failed-login counter (audit #4)")
	}
	if !strings.Contains(captcha, "AdminRateLimit(") {
		t.Errorf("captcha/issue must keep a per-IP limiter that does not reset on success, got: %s", captcha)
	}
	login, ok := found["/admin/api/auth/login"]
	if !ok {
		t.Fatal("login route not found in app.go")
	}
	if !strings.Contains(login, `LoginRateLimit(rdb, 10, 15*time.Minute, "login")`) {
		t.Errorf("login must use LoginRateLimit with its own scope, got: %s", login)
	}
}
