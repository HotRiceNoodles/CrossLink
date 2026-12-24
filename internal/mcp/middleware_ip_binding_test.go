package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

// Review H1: the MCP entry carries the same IP binding and sits behind the
// same per-IP auth-failure lock as the gateway Auth middleware.

// stubIPPolicy records what the entry hands to the policy and answers with a
// fixed verdict.
type stubIPPolicy struct {
	err   error
	key   *model.APIKey
	ip    string
	lang  string
	calls int
}

func (s *stubIPPolicy) Check(key *model.APIKey, clientIP, lang string) error {
	s.calls++
	s.key, s.ip, s.lang = key, clientIP, lang
	return s.err
}

func mcpIPRouter(t *testing.T, ipPolicy service.IPPolicy) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(MCPAuth("cfg-key", &mockKeyValidator{key: &model.APIKey{ID: 42}}, nil, ipPolicy, nil, nil))
	r.POST("/:server", func(c *gin.Context) { c.String(http.StatusOK, "reached") })
	return r
}

func TestMCPAuth_IPBindingDeniesOutsideTheAllowedAddresses(t *testing.T) {
	r := mcpIPRouter(t, &stubIPPolicy{err: errors.New("client address not allowed")})

	w := mcpWindowServe(t, r, map[string]string{"x-api-key": "db-key", "Accept-Language": "en-US"})

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d body=%s, want 403", w.Code, w.Body.String())
	}
	if body := w.Body.String(); !strings.Contains(body, "ip_binding_denied") || strings.Contains(body, "reached") {
		t.Fatalf("body must name the denial and not reach the handler: %s", body)
	}
}

func TestMCPAuth_IPBindingPolicySeesTheKeyAndTheClient(t *testing.T) {
	pol := &stubIPPolicy{}
	r := mcpIPRouter(t, pol)

	req := httptest.NewRequest(http.MethodPost, "/test", nil)
	req.RemoteAddr = "198.51.100.7:4000"
	req.Header.Set("x-api-key", "db-key")
	req.Header.Set("Accept-Language", "en-US")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "reached") {
		t.Fatalf("an allowed client must pass, got %d body=%s", w.Code, w.Body.String())
	}
	if pol.calls != 1 || pol.key == nil || pol.key.ID != 42 {
		t.Fatalf("policy must be consulted once with the authenticated key, got calls=%d key=%v", pol.calls, pol.key)
	}
	if pol.ip != "198.51.100.7" {
		t.Errorf("policy client ip = %q, want the request's address", pol.ip)
	}
	if pol.lang != "en" {
		t.Errorf("policy locale = %q, want the request's Accept-Language mapped like the gateway", pol.lang)
	}
}

func TestMCPAuth_NilIPPolicyRestrictsNothing(t *testing.T) {
	r := mcpIPRouter(t, nil)

	if w := mcpWindowServe(t, r, map[string]string{"x-api-key": "db-key"}); w.Code != http.StatusOK {
		t.Fatalf("nil policy must not deny, got %d body=%s", w.Code, w.Body.String())
	}
}

// keyedValidator accepts exactly one key; everything else is not a database
// key.
type keyedValidator struct{ valid string }

func (v *keyedValidator) Validate(_ context.Context, rawKey string) (*model.APIKey, error) {
	if rawKey == v.valid {
		return &model.APIKey{ID: 42}, nil
	}
	return nil, errNotADatabaseKey
}

// The in-process failure counter is process-wide and keyed by IP, so these
// tests send from an address of their own and start from a clean count.
const mcpLockTestIP = "198.51.100.9"

// mcpLockedRouter mounts the lock ahead of the entry, as app.go does.
func mcpLockedRouter(t *testing.T, validator KeyValidator) *gin.Engine {
	t.Helper()
	middleware.ClearAuthFailures(nil, mcpLockTestIP, "")
	t.Cleanup(func() { middleware.ClearAuthFailures(nil, mcpLockTestIP, "") })
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AuthFailureLimit(nil, 2, time.Minute, ""))
	r.Use(MCPAuth("cfg-key", validator, nil, nil, nil, nil))
	r.POST("/:server", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	return r
}

func serveLocked(t *testing.T, r *gin.Engine, apiKey string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/test", nil)
	req.RemoteAddr = mcpLockTestIP + ":4000"
	req.Header.Set("x-api-key", apiKey)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestMCPAuth_AuthFailuresLockTheIPLikeTheGateway(t *testing.T) {
	r := mcpLockedRouter(t, &mockKeyValidator{err: errNotADatabaseKey})

	var got []int
	for _, key := range []string{"wrong-key-1", "wrong-key-2", "wrong-key-3"} {
		got = append(got, serveLocked(t, r, key).Code)
	}

	// Two DIFFERENT wrong keys fill the limit; the third request is refused
	// before the credential check.
	if want := []int{http.StatusUnauthorized, http.StatusUnauthorized, http.StatusTooManyRequests}; got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("statuses = %v, want %v", got, want)
	}
}

// One stale key is one credential, however often it is retried. It is
// refused on its own after five tries, while a valid key from the same
// address keeps working: the batch job still holding a revoked key no longer
// takes the whole address down with it.
func TestMCPAuth_OneStaleKeyDoesNotLockTheAddress(t *testing.T) {
	r := mcpLockedRouter(t, &keyedValidator{valid: "good-key"})

	var got []int
	for i := 0; i < 5; i++ {
		got = append(got, serveLocked(t, r, "revoked-key").Code)
	}
	got = append(got,
		serveLocked(t, r, "revoked-key").Code,
		serveLocked(t, r, "good-key").Code,
	)
	want := []int{401, 401, 401, 401, 401, 429, 200}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("statuses = %v, want %v", got, want)
		}
	}
}

func TestMCPAuth_SuccessClearsTheAuthFailures(t *testing.T) {
	r := mcpLockedRouter(t, &keyedValidator{valid: "good-key"})

	// Without the reset on success the third request would already sit at the
	// limit and get 429.
	got := []int{
		serveLocked(t, r, "wrong-key").Code,
		serveLocked(t, r, "good-key").Code,
		serveLocked(t, r, "wrong-key").Code,
	}
	if want := []int{http.StatusUnauthorized, http.StatusOK, http.StatusUnauthorized}; got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("statuses = %v, want %v", got, want)
	}
}

func TestMCPAuth_BackendOutageIsNotAnAuthFailure(t *testing.T) {
	r := mcpLockedRouter(t, &mockKeyValidator{err: service.ErrAuthUnavailable})

	for i := 0; i < 3; i++ {
		w := serveLocked(t, r, "any-key")
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("request %d: status = %d body=%s, want 503", i+1, w.Code, w.Body.String())
		}
		if w.Header().Get("Retry-After") == "" {
			t.Errorf("request %d: 503 must carry Retry-After", i+1)
		}
	}
}

func TestMCPAuth_ExpiredServiceKeyIsRefusedWithoutCounting(t *testing.T) {
	// KeyService.Validate returns service.ErrKeyExpired for an expired key.
	r := mcpLockedRouter(t, &mockKeyValidator{err: service.ErrKeyExpired})

	for i := 0; i < 3; i++ {
		w := serveLocked(t, r, "expired-key")
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "expired") {
			t.Fatalf("request %d: status = %d body=%s, want 403 api key has expired", i+1, w.Code, w.Body.String())
		}
	}
}
