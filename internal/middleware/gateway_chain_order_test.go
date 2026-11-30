package middleware

// Audits #5 / #22: in the gateway chain Auth runs AHEAD of body buffering and
// template assembly (the registration order lives in internal/app and is
// pinned by gateway_chain_order_test.go there). This exercises the property
// on the real middleware: a request without credentials is rejected without
// its body ever being read and without consulting the template registry.

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/crosslink/internal/service"
)

// forbidRead fails the test if anything reads the request body.
type forbidRead struct {
	t *testing.T
}

func (r forbidRead) Read([]byte) (int, error) {
	r.t.Error("request body was read before the caller was authenticated")
	return 0, errors.New("body must not be read")
}

func newGatewayOrderRouter(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	// nil DB on purpose: reaching the registry would panic, so a stray
	// pre-auth template lookup cannot pass silently.
	reg := service.NewTemplateRegistry(nil)

	r := gin.New()
	// Same relative order as the gwGroup chain in internal/app.
	r.Use(AuthFailureLimit(nil, 20, time.Minute, ""))
	r.Use(Auth("root-key", nil, nil, nil, nil, nil))
	r.Use(ConcurrencyLimit(8))
	r.Use(ReadBodyWithBudget(10<<20, NewInflightBodyBudget(0), 0))
	r.Use(ContextAssembler(reg, nil))
	r.POST("/v1/chat/completions", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	return r
}

func TestGatewayChain_UnauthenticatedRejectedBeforeBodyRead(t *testing.T) {
	t.Parallel()
	r := newGatewayOrderRouter(t)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", forbidRead{t})
	req.Header.Set("Content-Type", "application/json")
	// A declared large length is exactly what an attacker sends without ever
	// delivering the body.
	req.ContentLength = 10 << 20
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 without touching the body: %s", w.Code, w.Body.String())
	}
}

func TestGatewayChain_UnauthenticatedTemplateLookupNotAnswered(t *testing.T) {
	t.Parallel()
	r := newGatewayOrderRouter(t)

	// Pre-auth this answered 404 template_not_found / 400 template_render_error
	// (echoing template and variable names) before the 401.
	for _, body := range []string{
		`{"model":"m","x_context":{"template":"does-not-exist"}}`,
		`{"model":"m","x_context":{"template":"does-not-exist","variables":{"a":1}}}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("body %s: status = %d, want 401 (template lookup must not run pre-auth): %s", body, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "template") {
			t.Fatalf("body %s: response leaks template information: %s", body, w.Body.String())
		}
	}
}

// Control for the two tests above: the same chain still reads the body and
// serves the request once the caller is authenticated.
func TestGatewayChain_AuthenticatedRequestStillServed(t *testing.T) {
	t.Parallel()
	r := newGatewayOrderRouter(t)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "root-key")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK || w.Body.String() != "ok" {
		t.Fatalf("authenticated request: status = %d body = %q, want 200 ok", w.Code, w.Body.String())
	}
}
