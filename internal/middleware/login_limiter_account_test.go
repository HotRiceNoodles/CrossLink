package middleware

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
)

// accountLoginRouter mounts the limiter ahead of a handler standing in for
// the login handler. answer decides the status; what the handler saw — the
// body it decoded, the account's failure count — comes back in headers.
func accountLoginRouter(t *testing.T, maxAttempts int, answer func(c *gin.Context, username string) int) (*gin.Engine, *redis.Client) {
	t.Helper()
	rdb, _ := setupTestRedis(t)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(LoginRateLimit(rdb, maxAttempts, time.Minute, "login"))
	r.POST("/admin/api/auth/login", func(c *gin.Context) {
		var input struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := c.ShouldBindJSON(&input); err != nil {
			c.Header("X-Body-Error", "true")
			c.Status(http.StatusBadRequest)
			return
		}
		c.Set("login_password", input.Password)
		c.Header("X-Account-Failures", strconv.Itoa(LoginAccountFailures(c)))
		c.Status(answer(c, input.Username))
	})
	return r, rdb
}

func postLogin(r *gin.Engine, ip, username, password string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	req := httptest.NewRequest(http.MethodPost, "/admin/api/auth/login", bytes.NewReader(body))
	req.RemoteAddr = net.JoinHostPort(ip, "4000")
	r.ServeHTTP(w, req)
	return w
}

var wrongPassword = func(*gin.Context, string) int { return http.StatusUnauthorized }

// Ten mistyped passwords lock that account from that address — not the
// colleague behind the same address, and not the account from elsewhere.
func TestLoginRateLimit_LimitIsPerAddressAndAccount(t *testing.T) {
	r, _ := accountLoginRouter(t, 3, wrongPassword)

	for i := 0; i < 3; i++ {
		assert.Equal(t, http.StatusUnauthorized, postLogin(r, "10.0.0.1", "alice", "bad").Code, "attempt %d", i+1)
	}
	assert.Equal(t, http.StatusTooManyRequests, postLogin(r, "10.0.0.1", "alice", "bad").Code, "that account from that address")
	assert.Equal(t, http.StatusUnauthorized, postLogin(r, "10.0.0.1", "bob", "bad").Code, "another account behind the same address signs in")
	assert.Equal(t, http.StatusUnauthorized, postLogin(r, "10.0.0.2", "alice", "bad").Code, "the same account from another address")
}

// Password spraying — one account after another — never fills a single
// account's limit, so the address has a cap of its own: three times the
// per-account limit, counted over failures only, and a valid login does not
// buy the address a fresh allowance.
func TestLoginRateLimit_AddressFailuresAreCappedAndNotBoughtBackBySuccess(t *testing.T) {
	r, rdb := accountLoginRouter(t, 2, func(c *gin.Context, username string) int {
		if username == "good" {
			return http.StatusOK
		}
		return http.StatusUnauthorized
	})

	for _, name := range []string{"u1", "u2", "u3", "u4", "u5"} {
		assert.Equal(t, http.StatusUnauthorized, postLogin(r, "10.0.0.3", name, "bad").Code)
	}
	assert.Equal(t, http.StatusOK, postLogin(r, "10.0.0.3", "good", "ok").Code)
	assert.Equal(t, http.StatusUnauthorized, postLogin(r, "10.0.0.3", "u6", "bad").Code, "the sixth failure is still let through")
	assert.Equal(t, http.StatusTooManyRequests, postLogin(r, "10.0.0.3", "u7", "bad").Code, "the seventh: the address has failed enough")
	assert.Equal(t, http.StatusTooManyRequests, postLogin(r, "10.0.0.3", "good", "ok").Code, "and its valid logins are refused with it")
	n, _ := rdb.Get(ctxBG(), "login_fail_ip:login:10.0.0.3").Int()
	assert.Equal(t, 2*loginFailMult, n)
}

// The handler is told how often the account failed from everywhere, and a
// success releases both the reserved slot and the account's failures.
func TestLoginRateLimit_HandlerSeesAccountFailuresAndSuccessForgetsThem(t *testing.T) {
	r, rdb := accountLoginRouter(t, 5, func(c *gin.Context, username string) int {
		if c.GetString("login_password") == "good" {
			return http.StatusOK
		}
		return http.StatusUnauthorized
	})

	assert.Equal(t, http.StatusUnauthorized, postLogin(r, "10.0.0.4", "alice", "bad").Code)
	assert.Equal(t, http.StatusUnauthorized, postLogin(r, "10.0.0.5", "alice", "bad").Code)
	w := postLogin(r, "10.0.0.6", "alice", "bad")
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Equal(t, "2", w.Header().Get("X-Account-Failures"), "failures from other addresses count too")

	assert.Equal(t, http.StatusOK, postLogin(r, "10.0.0.7", "alice", "good").Code)
	released, _ := rdb.Exists(ctxBG(), "login_limit:login:10.0.0.7:"+limiterDigest("alice")).Result()
	assert.Zero(t, released, "a success releases the reserved slot")

	w = postLogin(r, "10.0.0.8", "alice", "bad")
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Equal(t, "0", w.Header().Get("X-Account-Failures"), "a success forgets the account's failures")
}

// The limiter only peeks at the body to learn the account; the handler gets
// it back unread, and a body too large to peek at names no account.
func TestLoginRateLimit_BodyIsHandedOnUnread(t *testing.T) {
	r, _ := accountLoginRouter(t, 5, func(*gin.Context, string) int { return http.StatusOK })

	for _, tc := range []struct {
		name, password, failures string
	}{
		{"login body", "pass1234", "0"},
		{"body past the peek", strings.Repeat("p", 3*loginSubjectPeek), "-1"},
	} {
		w := postLogin(r, "10.0.0.8", "alice", tc.password)
		assert.Equal(t, http.StatusOK, w.Code, tc.name)
		assert.Empty(t, w.Header().Get("X-Body-Error"), "%s: the handler must decode the whole body", tc.name)
		assert.Equal(t, tc.failures, w.Header().Get("X-Account-Failures"), tc.name)
	}
}

// A body naming an account without a password is not a login: it keeps the
// per-address limit — varying the name must not buy an address more attempts —
// and it never fails an account into a captcha.
func TestLoginRateLimit_ANameWithoutAPasswordIsCountedPerAddress(t *testing.T) {
	r, rdb := accountLoginRouter(t, 3, wrongPassword)

	for i := 0; i < 4; i++ {
		w := httptest.NewRecorder()
		body, _ := json.Marshal(map[string]string{"username": "user" + strconv.Itoa(i)})
		req := httptest.NewRequest(http.MethodPost, "/admin/api/auth/login", bytes.NewReader(body))
		req.RemoteAddr = net.JoinHostPort("10.0.0.11", "4000")
		r.ServeHTTP(w, req)
		if i < 3 {
			assert.Equal(t, http.StatusUnauthorized, w.Code, "request %d", i+1)
			assert.Equal(t, "-1", w.Header().Get("X-Account-Failures"), "request %d names no account", i+1)
		} else {
			assert.Equal(t, http.StatusTooManyRequests, w.Code, "the address has had its attempts, whatever names it sent")
		}
	}
	failed, _ := rdb.Keys(ctxBG(), "login_fail_acct:*").Result()
	assert.Empty(t, failed, "no account was failed by these")
}

// captcha_required means the password was never looked at: it must not cost
// one of the account's attempts.
func TestLoginRateLimit_RefusedBeforeCredentialsCostsNoSlot(t *testing.T) {
	captchaRequired := func(*gin.Context, string) int { return http.StatusBadRequest }
	r, rdb := accountLoginRouter(t, 2, captchaRequired)

	for i := 0; i < 10; i++ {
		assert.Equal(t, http.StatusBadRequest, postLogin(r, "10.0.0.9", "alice", "x").Code, "request %d must keep reaching the handler", i+1)
	}
	reserved, _ := rdb.Exists(ctxBG(), "login_limit:login:10.0.0.9:"+limiterDigest("alice")).Result()
	assert.Zero(t, reserved, "every reserved slot is given back")
}

// The count the login handler steps up on is the one the captcha-issue route
// asks about by name.
func TestLoginFailuresForAccount(t *testing.T) {
	r, rdb := accountLoginRouter(t, 5, wrongPassword)
	postLogin(r, "10.0.0.10", "alice", "bad")
	postLogin(r, "10.0.0.11", "alice", "bad")

	assert.Equal(t, 2, LoginFailuresForAccount(ctxBG(), rdb, "alice"))
	assert.Equal(t, 0, LoginFailuresForAccount(ctxBG(), rdb, "bob"), "another account")
	assert.Equal(t, 0, LoginFailuresForAccount(ctxBG(), rdb, ""), "no account named")
	assert.Equal(t, 0, LoginFailuresForAccount(ctxBG(), nil, "alice"), "no Redis")
}
