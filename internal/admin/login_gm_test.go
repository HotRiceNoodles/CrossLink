package admin

import (
	"bytes"
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tjfoc/gmsm/sm3"
)

// The admin session in GM mode: login, the JWT it mints, the middleware that
// verifies it, logout revocation and the cookie flags — over the real routes,
// the real user repository and miniredis, with only the crypto provider
// switched. The signature check below recomputes HMAC-SM3 by hand, so it does
// not compare the provider with itself.

// newGMRig is newLoginRig in GM mode plus the authenticated side of the
// session, wired the way app.go wires it.
func newGMRig(t *testing.T) *stepUpRig {
	t.Helper()
	rig := newLoginRig(t, true, "gm")
	rig.r.GET("/admin/api/me", JWTAuthMiddlewareWithRevocation(rig.cfg, rig.db, rig.cp, rig.rdb),
		func(c *gin.Context) { c.String(http.StatusOK, c.GetString("username")) })
	rig.r.POST("/admin/api/auth/logout", LogoutHandler(rig.cfg, nil, rig.rdb))
	return rig
}

func assertSignedWithHMACSM3(t *testing.T, token, secret string) {
	t.Helper()
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3, "a JWT has three parts")
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"alg":"HMACSM3","typ":"JWT"}`, string(header))

	mac := hmac.New(sm3.New, []byte(secret))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	require.NoError(t, err)
	assert.True(t, hmac.Equal(sig, mac.Sum(nil)), "signature is HMAC-SM3 over header.payload with the configured secret")
}

func sessionCall(r *gin.Engine, method, path, bearer string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = "198.51.100.77:4000"
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	r.ServeHTTP(w, req)
	return w
}

func adminCookieOf(t *testing.T, w *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	for _, c := range w.Result().Cookies() {
		if c.Name == "admin_token" {
			return c
		}
	}
	t.Fatal("login did not set the admin_token cookie")
	return nil
}

func loginToken(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.NotEmpty(t, body.Data.Token)
	return body.Data.Token
}

// What docs/gm-deployment-guide.md §5.3 asks an operator to check by hand
// after deploying GM — decode the admin JWT and find alg=HMACSM3 — plus the
// rest of the session on top of that token.
func TestLoginGM_SessionRunsOnHMACSM3(t *testing.T) {
	rig := newGMRig(t)
	token := loginToken(t, rig.login(t, "198.51.100.1", map[string]any{"username": "alice", "password": "pass1234"}))
	assertSignedWithHMACSM3(t, token, rig.cfg.JWTSecret)

	// The cookie carries the same token, and verifies the same way.
	cookie := adminCookieOf(t, rig.login(t, "198.51.100.2", map[string]any{"username": "alice", "password": "pass1234"}))
	assertSignedWithHMACSM3(t, cookie.Value, rig.cfg.JWTSecret)
	assert.True(t, cookie.HttpOnly)
	assert.Equal(t, "/", cookie.Path)

	me := sessionCall(rig.r, http.MethodGet, "/admin/api/me", token)
	require.Equal(t, http.StatusOK, me.Code, me.Body.String())
	assert.Equal(t, "alice", me.Body.String())

	me = sessionCall(rig.r, http.MethodGet, "/admin/api/me", "", cookie)
	require.Equal(t, http.StatusOK, me.Code, me.Body.String())

	// A signature that does not verify is refused, whatever the header says.
	forged := token[:strings.LastIndex(token, ".")] + ".AAAA"
	me = sessionCall(rig.r, http.MethodGet, "/admin/api/me", forged)
	assert.Equal(t, http.StatusUnauthorized, me.Code)

	// Logout denylists the session the token names: the GM-signed token goes
	// through the same revocation path as any other.
	lo := sessionCall(rig.r, http.MethodPost, "/admin/api/auth/logout", token)
	require.Equal(t, http.StatusOK, lo.Code, lo.Body.String())
	me = sessionCall(rig.r, http.MethodGet, "/admin/api/me", token)
	assert.Equal(t, http.StatusUnauthorized, me.Code)
	assert.Contains(t, me.Body.String(), "session revoked")
}

// Switching a deployment to GM does not end the sessions issued before the
// switch: the verifying side accepts the HS256 they were signed with. (Keys
// are different — see TestKeyServiceGM_* in internal/service.)
func TestLoginGM_SessionsMintedBeforeTheSwitchStillVerify(t *testing.T) {
	rig := newGMRig(t)
	var alice model.User
	require.NoError(t, rig.db.Where("username = ?", "alice").First(&alice).Error)

	standard, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	old, err := generateTokenWithSessionID(&alice, model.RoleAdmin, 0, 0, "", "session-from-before-the-switch", rig.cfg, standard)
	require.NoError(t, err)
	assert.Contains(t, old, "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9", "minted as HS256")

	me := sessionCall(rig.r, http.MethodGet, "/admin/api/me", old)
	require.Equal(t, http.StatusOK, me.Code, me.Body.String())
	assert.Equal(t, "alice", me.Body.String())
}

// The admin cookie is marked Secure only when the request verifiably came in
// over TLS: directly, or through a trusted proxy that says so — the GM entry
// is gm-proxy sending X-Forwarded-Proto: https.
func TestLoginGM_CookieIsSecureOnlyBehindATrustedTLSEntry(t *testing.T) {
	rig := newGMRig(t)
	require.NoError(t, middleware.SetTrustedProxies([]string{"127.0.0.1"}))
	t.Cleanup(func() { _ = middleware.SetTrustedProxies(nil) })

	loginFrom := func(remote string, headers map[string]string) *httptest.ResponseRecorder {
		b, err := json.Marshal(map[string]any{"username": "alice", "password": "pass1234"})
		require.NoError(t, err)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/api/auth/login", bytes.NewReader(b))
		req.RemoteAddr = remote
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rig.r.ServeHTTP(w, req)
		return w
	}

	direct := adminCookieOf(t, loginFrom("198.51.100.5:4000", nil))
	assert.False(t, direct.Secure, "in the clear: no Secure")

	viaProxy := adminCookieOf(t, loginFrom("127.0.0.1:4000", map[string]string{
		"X-Forwarded-Proto": "https", "X-Forwarded-For": "198.51.100.6",
	}))
	assert.True(t, viaProxy.Secure, "through the trusted proxy over TLS: Secure")

	spoofed := adminCookieOf(t, loginFrom("198.51.100.7:4000", map[string]string{"X-Forwarded-Proto": "https"}))
	assert.False(t, spoofed.Secure, "a peer that is not a trusted proxy is not believed")

	logout := sessionCall(rig.r, http.MethodPost, "/admin/api/auth/logout", "", viaProxy)
	require.Equal(t, http.StatusOK, logout.Code)
	cleared := false
	for _, c := range logout.Result().Cookies() {
		if c.Name == "admin_token" {
			cleared = true
			assert.Empty(t, c.Value, "the cookie is cleared on logout")
		}
	}
	assert.True(t, cleared, "logout clears the admin cookie")
}

// The per-account step-up holds a guesser that spreads its attempts over
// addresses, and it works the same in GM mode: it looks at failure counters
// in Redis, not at the crypto provider. This pins that nothing in the GM
// wiring bypasses it. (TestLogin_StepsUpToOneAccountThatKeepsFailingAcrossAddresses
// is the full behaviour, under the standard provider.)
func TestLoginGM_FailingAnAccountStepsItUpToACaptcha(t *testing.T) {
	rig := newGMRig(t)
	right := func(user string) map[string]any {
		return map[string]any{"username": user, "password": "pass1234"} // alice and bob share the password
	}

	// One failure short of the threshold: no captcha is asked, and the right
	// password gets in.
	for i := 0; i < middleware.LoginAccountStepUpAfter-1; i++ {
		require.Equal(t, http.StatusUnauthorized, rig.wrongPassword(t, fmt.Sprintf("203.0.113.%d", 10+i), "bob"))
	}
	assert.Equal(t, http.StatusOK, rig.login(t, "203.0.113.99", right("bob")).Code)

	// At the threshold the account is asked for a captcha from anywhere, the
	// right password included.
	for i := 0; i < middleware.LoginAccountStepUpAfter; i++ {
		require.Equal(t, http.StatusUnauthorized, rig.wrongPassword(t, fmt.Sprintf("203.0.113.%d", 20+i), "alice"))
	}
	steppedUp := rig.login(t, "203.0.113.99", right("alice"))
	require.Equal(t, http.StatusBadRequest, steppedUp.Code, steppedUp.Body.String())
	var body struct {
		ErrorCode string `json:"error_code"`
	}
	require.NoError(t, json.Unmarshal(steppedUp.Body.Bytes(), &body))
	assert.Equal(t, "captcha_required", body.ErrorCode)
}
