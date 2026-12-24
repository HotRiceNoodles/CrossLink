package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/captcha"
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// stepUpRig wires the login routes the way app.go does — the limiter, then
// LoginHandler, and the public captcha-issue route — with the captcha gate
// switched off for everyone.
type stepUpRig struct {
	r     *gin.Engine
	rdb   *redis.Client
	store *captcha.RedisStore // nil when the gate has no provider
	// What the login routes were wired with, for tests that add the
	// authenticated side of the session to the same engine.
	cfg config.AdminConfig
	cp  crypto.CryptoProvider
	db  *gorm.DB
}

func newStepUpRig(t *testing.T, withProvider bool) *stepUpRig {
	t.Helper()
	return newLoginRig(t, withProvider, "standard")
}

func newLoginRig(t *testing.T, withProvider bool, mode string) *stepUpRig {
	t.Helper()
	db := setupLoginTestDB(t)
	alice := seedLoginUser(t, db, "alice", "pass1234")
	require.NoError(t, db.Create(&model.User{Username: "bob", PasswordHash: alice.PasswordHash, DisplayName: "bob", RoleID: alice.RoleID, Status: 1}).Error)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	var provider captcha.Provider
	store := captcha.NewRedisStore(rdb, "captcha:")
	if withProvider {
		provider = captcha.NewSliderProvider(store, captcha.DefaultSliderConfig(), "")
	}
	const secret = "test-jwt-secret-0123456789abcdef-test"
	gate := captcha.NewGate(provider, captcha.CaptchaGateConfig{
		Enabled: false, TrustDays: 7, TrustIPMask: 24, RedisFailOpen: true,
	}, []byte(secret))
	cfg := config.AdminConfig{JWTSecret: secret, TokenExpiry: 1}
	cp, err := crypto.NewProvider(mode)
	require.NoError(t, err)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/admin/api/auth/captcha/issue", CaptchaIssueHandler(gate, repository.NewUserRepo(db), rdb))
	r.POST("/admin/api/auth/login", middleware.LoginRateLimit(rdb, 10, 15*time.Minute, "login"),
		LoginHandler(repository.NewUserRepo(db), nil, repository.NewRoleRepo(db), nil, cfg, nil, cp, gate, nil))
	return &stepUpRig{r: r, rdb: rdb, store: store, cfg: cfg, cp: cp, db: db}
}

func (rig *stepUpRig) login(t *testing.T, ip string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/auth/login", bytes.NewReader(b))
	req.RemoteAddr = net.JoinHostPort(ip, "4000")
	rig.r.ServeHTTP(w, req)
	return w
}

func (rig *stepUpRig) wrongPassword(t *testing.T, ip, username string) int {
	t.Helper()
	return rig.login(t, ip, map[string]any{"username": username, "password": "nope-1234"}).Code
}

func (rig *stepUpRig) issue(t *testing.T, query string) (int, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/api/auth/captcha/issue"+query, nil)
	req.RemoteAddr = "198.51.100.200:4000"
	rig.r.ServeHTTP(w, req)
	var body struct {
		ErrorCode string         `json:"error_code"`
		Data      map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), w.Body.String())
	if body.ErrorCode != "" {
		return w.Code, map[string]any{"error_code": body.ErrorCode}
	}
	return w.Code, body.Data
}

// Someone guessing one account's password, each guess from another address,
// is past every per-address limit. Once the account has failed LoginAccountStepUpAfter
// times its logins are asked for a captcha although the gate is off for
// everyone else: the real owner solves one and is in, the guesser is held.
func TestLogin_StepsUpToOneAccountThatKeepsFailingAcrossAddresses(t *testing.T) {
	rig := newStepUpRig(t, true)
	guessers := []string{"198.51.100.1", "198.51.100.2", "198.51.100.3", "198.51.100.4", "198.51.100.5"}
	correct := map[string]any{"username": "alice", "password": "pass1234"}

	// One failure short: no captcha is asked, from anywhere.
	for _, ip := range guessers[:middleware.LoginAccountStepUpAfter-1] {
		require.Equal(t, http.StatusUnauthorized, rig.wrongPassword(t, ip, "bob"))
	}
	assert.Equal(t, http.StatusOK, rig.login(t, "198.51.100.9", map[string]any{"username": "bob", "password": "pass1234"}).Code)

	for _, ip := range guessers {
		require.Equal(t, http.StatusUnauthorized, rig.wrongPassword(t, ip, "alice"))
	}
	w := rig.login(t, "198.51.100.9", correct)
	assert.Equal(t, http.StatusBadRequest, w.Code, "the right password is now asked for a captcha: %s", w.Body.String())
	assert.Contains(t, w.Body.String(), "captcha_required")

	// The issue route hands out a challenge for that account alone — and
	// for a name that is not an account but is being guessed just the same:
	// a login for it is refused the same way, so nothing tells the two apart.
	for _, ip := range guessers {
		require.Equal(t, http.StatusUnauthorized, rig.wrongPassword(t, ip, "ghost"))
	}
	w = rig.login(t, "198.51.100.9", map[string]any{"username": "ghost", "password": "whatever"})
	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "captcha_required")
	code, data := rig.issue(t, "?username=alice")
	assert.Equal(t, http.StatusOK, code, "%v", data)
	assert.NotEmpty(t, data["captcha_id"], "%v", data)
	code, data = rig.issue(t, "?username=ghost")
	assert.Equal(t, http.StatusOK, code, "%v", data)
	assert.NotEmpty(t, data["captcha_id"], "%v", data)
	for _, query := range []string{"", "?username=bob", "?username=nobody"} {
		code, data := rig.issue(t, query)
		assert.Equal(t, http.StatusNotFound, code, "%q: %v", query, data)
		assert.Equal(t, "captcha_disabled", data["error_code"], "%q", query)
	}

	// The real owner solves it and is let in; the device is remembered.
	require.NoError(t, rig.store.Save(context.Background(), "cap-step-up",
		captcha.StoredChallenge{GapX: 100, IP: "198.51.100.9"}, 5*time.Minute))
	w = rig.login(t, "198.51.100.9", map[string]any{
		"username": "alice", "password": "pass1234",
		"captcha_id":     "cap-step-up",
		"captcha_answer": map[string]any{"final_x": 100, "points": passingTrajectory(100)},
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var trusted bool
	for _, c := range w.Result().Cookies() {
		trusted = trusted || c.Name == captcha.TrustCookieName
	}
	assert.True(t, trusted, "a device that cleared the step-up is remembered")

	// The success forgot the account's failures: other devices are not
	// asked either.
	assert.Equal(t, http.StatusOK, rig.login(t, "198.51.100.8", correct).Code)
	code, data = rig.issue(t, "?username=alice")
	assert.Equal(t, http.StatusNotFound, code, "%v", data)
}

// With no captcha provider there is nothing to ask for. The account is not
// locked — that would let anyone shut an administrator out by failing on
// their behalf five times — so the login goes through as before.
func TestLogin_NoStepUpWithoutACaptchaProvider(t *testing.T) {
	rig := newStepUpRig(t, false)
	for i := 1; i <= middleware.LoginAccountStepUpAfter+2; i++ {
		require.Equal(t, http.StatusUnauthorized, rig.wrongPassword(t, "198.51.100."+strconv.Itoa(i), "alice"))
	}
	assert.Equal(t, http.StatusOK, rig.login(t, "198.51.100.9", map[string]any{"username": "alice", "password": "pass1234"}).Code)
	code, data := rig.issue(t, "?username=alice")
	assert.Equal(t, http.StatusNotFound, code, "%v", data)
}
