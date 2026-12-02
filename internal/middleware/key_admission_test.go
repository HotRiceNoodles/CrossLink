package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

type spyIPPolicy struct {
	calls int
	err   error
}

func (s *spyIPPolicy) Check(*model.APIKey, string, string) error {
	s.calls++
	return s.err
}

type spyWindowPolicy struct {
	calls int
	err   error
}

func (s *spyWindowPolicy) Check(*model.APIKey, time.Time) error {
	s.calls++
	return s.err
}

type staticOrgChecker struct {
	org *model.Organization
}

func (s staticOrgChecker) Get(context.Context, int64) *model.Organization { return s.org }

// Verify canonical order: org disablement -> IP binding -> time window.
func TestCheckKeyAdmission_CanonicalOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	orgID := int64(5)
	key := &model.APIKey{ID: 11, KeyPrefix: "cl-test", OrgID: &orgID, Status: 1}

	newCtx := func() *gin.Context {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		c.Request.RemoteAddr = "198.51.100.10:1234"
		return c
	}

	// 1. Disabled org short-circuits before IP and window policies.
	ipPol := &spyIPPolicy{err: errors.New("ip denied")}
	winPol := &spyWindowPolicy{err: &service.TimeWindowError{}}
	denial := CheckKeyAdmission(newCtx(), key, KeyAdmissionPolicies{
		OrgStatus: staticOrgChecker{org: &model.Organization{ID: orgID, Status: 0}},
		IP:        ipPol,
		Window:    winPol,
		Surface:   "gateway",
	})
	if denial == nil || denial.Code != KeyDenyOrgDisabled {
		t.Fatalf("expected KeyDenyOrgDisabled, got %+v", denial)
	}
	if ipPol.calls != 0 || winPol.calls != 0 {
		t.Fatalf("disabled org must short-circuit IP/window checks, got ip=%d win=%d", ipPol.calls, winPol.calls)
	}

	// 2. Active org + IP denial short-circuits before window policy.
	denial = CheckKeyAdmission(newCtx(), key, KeyAdmissionPolicies{
		OrgStatus: staticOrgChecker{org: &model.Organization{ID: orgID, Status: 1}},
		IP:        ipPol,
		Window:    winPol,
		Surface:   "gateway",
	})
	if denial == nil || denial.Code != KeyDenyIPBinding {
		t.Fatalf("expected KeyDenyIPBinding, got %+v", denial)
	}
	if ipPol.calls != 1 || winPol.calls != 0 {
		t.Fatalf("IP denial must short-circuit window check, got ip=%d win=%d", ipPol.calls, winPol.calls)
	}

	// 3. Active org + allowed IP + window denial returns KeyDenyTimeWindow + RetryAfter.
	ipPol.err = nil
	next := time.Now().UTC().Add(30 * time.Minute).Truncate(time.Second)
	winPol.err = &service.TimeWindowError{NextOpen: next, TZ: "UTC"}
	denial = CheckKeyAdmission(newCtx(), key, KeyAdmissionPolicies{
		OrgStatus: staticOrgChecker{org: &model.Organization{ID: orgID, Status: 1}},
		IP:        ipPol,
		Window:    winPol,
		Surface:   "gateway",
	})
	if denial == nil || denial.Code != KeyDenyTimeWindow || denial.RetryAfter == "" {
		t.Fatalf("expected KeyDenyTimeWindow with RetryAfter, got %+v", denial)
	}

	// 4. All policies allow -> nil denial.
	winPol.err = nil
	if denial := CheckKeyAdmission(newCtx(), key, KeyAdmissionPolicies{
		OrgStatus: staticOrgChecker{org: &model.Organization{ID: orgID, Status: 1}},
		IP:        ipPol,
		Window:    winPol,
		Surface:   "gateway",
	}); denial != nil {
		t.Fatalf("expected nil denial when all policies pass, got %+v", denial)
	}
}

// Verify debug replay enforces the same shared CheckKeyAdmission policies as
// gateway Auth (disabled org, IP binding, time window).
func TestReplay_EnforcesSharedKeyAdmissionPolicies(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("sqlite: %v", err)
	}
	if err := gdb.AutoMigrate(&model.APIKey{}, &model.APIKeyHash{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cp, err := crypto.NewProvider("standard")
	if err != nil {
		t.Fatalf("crypto: %v", err)
	}
	keySvc := service.NewKeyService(repository.NewAPIKeyRepo(gdb), repository.NewAPIKeyHashRepo(gdb), gdb, cp, nil)

	orgID := int64(9)
	if err := gdb.Create(&model.APIKey{
		ID:        77,
		Name:      "replay-policy-key",
		KeyHash:   "hash-77",
		KeyPrefix: "cl-rep",
		OrgID:     &orgID,
		Status:    1,
	}).Error; err != nil {
		t.Fatalf("seed key: %v", err)
	}

	org := &model.Organization{ID: orgID, Status: 0}
	ipPol := &spyIPPolicy{err: errors.New("ip denied")}
	winPol := &spyWindowPolicy{err: &service.TimeWindowError{NextOpen: time.Now().Add(time.Hour)}}

	r := setupRouter()
	_ = r.SetTrustedProxies(nil)
	r.Use(Auth("", keySvc, nil, ipPol, winPol, staticOrgChecker{org: org}))
	r.GET("/test", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })

	// 1. Disabled org denied on replay
	w := replayRequest(r, MintReplayToken(77), "127.0.0.1:5555")
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "organization is disabled") {
		t.Fatalf("replay with disabled org: want 403 organization is disabled, got %d %s", w.Code, w.Body.String())
	}

	// 2. Active org + IP binding denied on replay
	org.Status = 1
	w = replayRequest(r, MintReplayToken(77), "127.0.0.1:5555")
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "forbidden") {
		t.Fatalf("replay with IP denial: want 403 forbidden, got %d %s", w.Code, w.Body.String())
	}

	// 3. Active org + IP allowed + time window denied on replay
	ipPol.err = nil
	w = replayRequest(r, MintReplayToken(77), "127.0.0.1:5555")
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "time_window_denied") || w.Header().Get("Retry-After") == "" {
		t.Fatalf("replay with time-window denial: want 403 time_window_denied + Retry-After, got %d %s", w.Code, w.Body.String())
	}

	// 4. All policies pass on replay
	winPol.err = nil
	w = replayRequest(r, MintReplayToken(77), "127.0.0.1:5555")
	if w.Code != http.StatusOK {
		t.Fatalf("replay with all policies passing: want 200, got %d %s", w.Code, w.Body.String())
	}
}

// Guard against Go's typed-nil interface trap when keySvc is nil.
func TestAuth_NilKeyServiceFallsBackToConfigKeyWithoutPanic(t *testing.T) {
	r := setupRouter()
	r.Use(Auth("cfg-master-key", nil, nil, nil, nil, nil))
	r.GET("/test", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("x-api-key", "cfg-master-key")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 with config key and nil keySvc, got %d body=%s", w.Code, w.Body.String())
	}
}
