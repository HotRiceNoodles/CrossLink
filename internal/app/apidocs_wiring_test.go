package app

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// /openapi.json is unauthenticated, so it follows apidocs.enabled: on, it
// serves the spec; off — the default since 2026-12-28 — the path is not routed
// at all. An instance publishes its API contract only when it is asked to.
func TestRegisterAPIDocs_FollowsTheSwitch(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name    string
		enabled bool
		want    int
	}{
		{"enabled", true, http.StatusOK},
		{"disabled", false, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := gin.New()
			registerAPIDocs(r, tc.enabled)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
			if w.Code != tc.want {
				t.Fatalf("GET /openapi.json with enabled=%v answered %d, want %d", tc.enabled, w.Code, tc.want)
			}
			if tc.enabled && w.Body.Len() == 0 {
				t.Fatal("enabled: empty body, want the spec")
			}
			// gin's own "404 page not found" is the expected disabled answer; the
			// spec itself must not be served.
			if !tc.enabled && w.Body.String() != "404 page not found" {
				t.Fatalf("disabled: body %q, want gin's plain 404", w.Body.String())
			}
		})
	}
}
