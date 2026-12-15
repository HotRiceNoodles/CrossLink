package admin

// Session revocation (audit #15, and the #24 follow-up): logout used to only
// clear the cookie and nothing on the server ever invalidated a token.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

var revocationTestCfg = config.AdminConfig{JWTSecret: "test-jwt-secret-0123456789abcdef-test", TokenExpiry: 1, Username: "alice"}

type revocationEnv struct {
	router  *gin.Engine
	db      *gorm.DB
	rdb     *redis.Client
	cp      crypto.CryptoProvider
	user    *model.User
	session string // one login of the user
}

func newRevocationEnv(t *testing.T) *revocationEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := setupLoginTestDB(t)
	u := seedLoginUser(t, db, "alice", "old-pass-1234")
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	r := gin.New()
	authed := r.Group("/admin/api", JWTAuthMiddlewareWithRevocation(revocationTestCfg, db, cp, rdb))
	authed.GET("/me", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	r.POST("/admin/api/auth/logout", LogoutHandler(revocationTestCfg, nil, rdb))

	session, err := GenerateToken(u, model.RoleAdmin, 0, 0, "", revocationTestCfg, cp)
	require.NoError(t, err)
	return &revocationEnv{router: r, db: db, rdb: rdb, cp: cp, user: u, session: session}
}

// signed mints a token with explicit claims, for cases GenerateToken cannot
// express (custom expiry, no session id, no version).
func (e *revocationEnv) signed(t *testing.T, claims Claims) string {
	t.Helper()
	token, err := jwt.NewWithClaims(e.cp.JWTSigningMethod(), claims).SignedString([]byte(revocationTestCfg.JWTSecret))
	require.NoError(t, err)
	return token
}

func (e *revocationEnv) claimsFor(id string, exp time.Time) Claims {
	return Claims{UserID: e.user.ID, Username: e.user.Username, RoleID: e.user.RoleID, RoleName: model.RoleAdmin,
		RegisteredClaims: jwt.RegisteredClaims{ID: id, ExpiresAt: jwt.NewNumericDate(exp),
			IssuedAt: jwt.NewNumericDate(time.Now()), Issuer: "crosslink"}}
}

func serveWith(router *gin.Engine, token string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/api/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	router.ServeHTTP(w, req)
	return w
}

// plainRouter uses the revocation-less middleware (the guard binary's).
func (e *revocationEnv) plainRouter() *gin.Engine {
	r := gin.New()
	r.GET("/admin/api/me", JWTAuthMiddleware(revocationTestCfg, e.db, e.cp), func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	return r
}

func (e *revocationEnv) logout(token string) *httptest.ResponseRecorder {
	return e.logoutWith(token, "")
}

// logoutWith sends the session to end as the cookie and/or the bearer of the
// logout request; either may be empty.
func (e *revocationEnv) logoutWith(cookie, bearer string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/auth/logout", nil)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "admin_token", Value: cookie})
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	e.router.ServeHTTP(w, req)
	return w
}

// An API client authenticates with a bearer token and sends no cookie: its
// logout has to end that session, not just a browser's.
func TestLogout_RevokesTheBearerSession(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)
	bearer, err := GenerateToken(e.user, model.RoleAdmin, 0, 0, "", revocationTestCfg, e.cp)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, serveWith(e.router, bearer).Code)

	assert.Equal(t, http.StatusOK, e.logoutWith("", bearer).Code)
	w := serveWith(e.router, bearer)
	assert.Equal(t, http.StatusUnauthorized, w.Code, "the bearer session ends with its logout")
	assert.Contains(t, w.Body.String(), "session revoked")
	assert.Equal(t, http.StatusOK, serveWith(e.router, e.session).Code, "the user's other session survives")
}

// A request carrying both credentials is one request acting as one identity —
// the cookie, exactly as the auth middleware resolves it. Only that session ends.
func TestLogout_CookieSessionIsTheOneRevoked(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)
	bearer, err := GenerateToken(e.user, model.RoleAdmin, 0, 0, "", revocationTestCfg, e.cp)
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, e.logoutWith(e.session, bearer).Code)
	assert.Equal(t, http.StatusUnauthorized, serveWith(e.router, e.session).Code, "the cookie session is revoked")
	assert.Equal(t, http.StatusOK, serveWith(e.router, bearer).Code, "the bearer presented alongside it is not")
}

func TestLogout_RevokesTheSession(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)

	assert.Equal(t, http.StatusOK, serveWith(e.router, e.session).Code, "a live session is accepted before logout")
	assert.Equal(t, http.StatusOK, e.logout(e.session).Code)
	w := serveWith(e.router, e.session)
	assert.Equal(t, http.StatusUnauthorized, w.Code, "a logged-out token must stop working, cookie or no cookie")
	assert.Contains(t, w.Body.String(), "session revoked")

	// Logout is per session: a second login of the same user survives.
	other, err := GenerateToken(e.user, model.RoleAdmin, 0, 0, "", revocationTestCfg, e.cp)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, serveWith(e.router, other).Code)
	e.logout(e.session) // replaying the logout changes nothing
	assert.Equal(t, http.StatusOK, serveWith(e.router, other).Code)
}

// The near-expiry auto-refresh reuses the session id on purpose (re-auth
// tokens stay bound); that is what makes a denylist keyed by session id also
// cover the refreshed copies.
func TestLogout_CoversTheRefreshedCopy(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)

	nearExpiry := e.signed(t, e.claimsFor("sess-refresh", time.Now().Add(2*time.Minute)))
	w := serveWith(e.router, nearExpiry)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	refreshed := w.Header().Get("X-Token-Refresh")
	require.NotEmpty(t, refreshed, "the middleware hands out a refreshed token")

	assert.Equal(t, http.StatusOK, e.logout(refreshed).Code)
	assert.Equal(t, http.StatusUnauthorized, serveWith(e.router, nearExpiry).Code, "the original token is revoked")
	w = serveWith(e.router, refreshed)
	assert.Equal(t, http.StatusUnauthorized, w.Code, "and so is the refreshed copy")
	assert.Empty(t, w.Header().Get("X-Token-Refresh"), "a revoked token is never refreshed again")
}

// #24 follow-up: a password change ends every other session of the user.
func TestPasswordChange_RevokesOtherSessions(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)

	stolen, err := GenerateToken(e.user, model.RoleAdmin, 0, 0, "", revocationTestCfg, e.cp)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, serveWith(e.router, stolen).Code)

	handler := ChangeForcedPasswordHandler(repository.NewUserRepo(e.db), repository.NewRoleRepo(e.db), nil, nil, revocationTestCfg, nil, e.cp)
	c, w := newTestContext(t, http.MethodPost, "/admin/api/auth/change-forced-password", map[string]any{
		"current_password": "old-pass-1234", "new_password": "new-pass-5678", "confirm_password": "new-pass-5678",
	})
	c.Set("user_id", e.user.ID)
	handler(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	assert.Equal(t, http.StatusUnauthorized, serveWith(e.router, stolen).Code, "the stolen session dies with the password change")
	assert.Equal(t, http.StatusUnauthorized, serveWith(e.router, e.session).Code, "so does every other earlier session")

	// The session that changed the password gets a fresh token in the response.
	var resp struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.Data.Token)
	assert.Equal(t, http.StatusOK, serveWith(e.router, resp.Data.Token).Code)
}

// The change-password page posts to the self-service endpoint for every role.
// A member's session reaches it through the real middleware, the change
// succeeds, and the token minted with it — sent as the cookie too — is what
// continues the session; the earlier one is revoked.
func TestPasswordChange_MemberSessionIsRotated(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)
	require.NoError(t, e.db.AutoMigrate(&model.TeamMember{}, &model.OrgMember{}))
	memberRole := model.Role{Name: model.RoleMember}
	require.NoError(t, e.db.Create(&memberRole).Error)
	hash, err := bcrypt.GenerateFromPassword([]byte("old-pass-1234"), bcrypt.MinCost)
	require.NoError(t, err)
	member := &model.User{Username: "bob", PasswordHash: string(hash), DisplayName: "bob", RoleID: memberRole.ID, Status: 1}
	require.NoError(t, e.db.Create(member).Error)
	session, err := GenerateToken(member, model.RoleMember, 0, 0, "", revocationTestCfg, e.cp)
	require.NoError(t, err)

	e.router.POST("/admin/api/auth/change-forced-password",
		JWTAuthMiddlewareWithRevocation(revocationTestCfg, e.db, e.cp, e.rdb),
		ChangeForcedPasswordHandler(repository.NewUserRepo(e.db), repository.NewRoleRepo(e.db), repository.NewOrgRepo(e.db), repository.NewTeamRepo(e.db), revocationTestCfg, nil, e.cp))

	c, w := newTestContext(t, http.MethodPost, "/admin/api/auth/change-forced-password", map[string]any{
		"current_password": "old-pass-1234", "new_password": "new-pass-5678", "confirm_password": "new-pass-5678",
	})
	c.Request.Header.Set("Authorization", "Bearer "+session)
	e.router.ServeHTTP(w, c.Request)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var resp struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.Data.Token)
	assert.Contains(t, w.Header().Get("Set-Cookie"), "admin_token=")

	assert.Equal(t, http.StatusUnauthorized, serveWith(e.router, session).Code, "the session that made the change is revoked")
	assert.Equal(t, http.StatusOK, serveWith(e.router, resp.Data.Token).Code, "the token returned with the change continues the session")
}

// The pages decide whether a password change is still due from this response,
// so it has to say. The flag is not in the token: the answer follows the row.
func TestPermissions_ReportWhetherAChangeIsDue(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)
	require.NoError(t, e.db.AutoMigrate(&model.RolePermission{}))
	e.router.GET("/admin/api/auth/permissions",
		JWTAuthMiddlewareWithRevocation(revocationTestCfg, e.db, e.cp, e.rdb),
		GetPermissionsHandler(repository.NewRoleRepo(e.db), nil))

	due := func() bool {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/api/auth/permissions", nil)
		req.Header.Set("Authorization", "Bearer "+e.session)
		e.router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Data struct {
				Due bool `json:"force_password_change"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		return resp.Data.Due
	}

	assert.False(t, due())
	require.NoError(t, e.db.Model(&model.User{}).Where("id = ?", e.user.ID).Update("force_password_change", true).Error)
	assert.True(t, due())
}

// An API client changing the password through /system/password ends every
// session too — the current one included: that endpoint mints no new token,
// so the caller signs in again with the new password.
func TestSystemChangePassword_RevokesSessions(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)
	require.NoError(t, e.db.AutoMigrate(&model.SystemSetting{}))
	hash, err := bcrypt.GenerateFromPassword([]byte("old-pass-1234"), bcrypt.MinCost)
	require.NoError(t, err)
	h := &SystemHandler{db: e.db, cfg: &config.AdminConfig{Username: "alice", PasswordHash: string(hash)}}

	assert.Equal(t, http.StatusOK, serveWith(e.router, e.session).Code)
	c, w := newTestContext(t, http.MethodPost, "/admin/api/system/password", map[string]any{
		"old_password": "old-pass-1234", "new_password": "new-pass-5678",
	})
	setAdminContext(c, e.user.ID, e.user.RoleID, model.RoleAdmin)
	h.ChangePassword(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	assert.Equal(t, http.StatusUnauthorized, serveWith(e.router, e.session).Code)
	after, err := repository.NewUserRepo(e.db).GetByID(context.Background(), e.user.ID)
	require.NoError(t, err)
	assert.NoError(t, bcrypt.CompareHashAndPassword([]byte(after.PasswordHash), []byte("new-pass-5678")))
}

func TestBumpTokenVersion_RevokesEverySession(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)
	plain := e.plainRouter()
	assert.Equal(t, http.StatusOK, serveWith(plain, e.session).Code)

	require.NoError(t, BumpTokenVersion(context.Background(), e.db, e.user.ID))
	assert.Equal(t, http.StatusUnauthorized, serveWith(plain, e.session).Code, "every token issued before the bump is revoked — without Redis too")
	assert.Equal(t, http.StatusUnauthorized, serveWith(e.router, e.session).Code)

	fresh, err := repository.NewUserRepo(e.db).GetByID(context.Background(), e.user.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, fresh.TokenVersion)
	token, err := GenerateToken(fresh, model.RoleAdmin, 0, 0, "", revocationTestCfg, e.cp)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, serveWith(plain, token).Code, "a token minted after the bump carries the new version")
}

func TestJWTAuth_TokensWithoutSessionID(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)
	legacy := e.signed(t, e.claimsFor("", time.Now().Add(time.Hour)))

	// With revocation enabled a token that cannot be revoked individually must re-login.
	assert.Equal(t, http.StatusUnauthorized, serveWith(e.router, legacy).Code)
	// Without Redis (the plain middleware) it is still honoured until it expires.
	assert.Equal(t, http.StatusOK, serveWith(e.plainRouter(), legacy).Code)
}

// Tokens minted before the token_version claim existed read as version 0 —
// the column default — and keep working; the upgrade does not log everyone
// out, and the first password change after it revokes them like any other.
func TestJWTAuth_PreVersionTokensKeepWorking(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)
	legacy := e.signed(t, e.claimsFor("sess-preversion", time.Now().Add(time.Hour)))
	assert.Equal(t, http.StatusOK, serveWith(e.router, legacy).Code)

	require.NoError(t, BumpTokenVersion(context.Background(), e.db, e.user.ID))
	assert.Equal(t, http.StatusUnauthorized, serveWith(e.router, legacy).Code)
}

// A page reload restores the session from /auth/permissions alone, so this
// response is where the console learns which team and organization it is in.
// team_id 0 is an answer in itself: the caller is in no team, and usage is
// empty for that reason.
func TestPermissions_ReportTeamAndOrganization(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)
	require.NoError(t, e.db.AutoMigrate(&model.Team{}, &model.TeamMember{}, &model.Organization{}, &model.OrgMember{}, &model.RolePermission{}))

	// The platform admin is resolved to no team and no organization by rule.
	memberRole := model.Role{Name: model.RoleMember}
	require.NoError(t, e.db.Create(&memberRole).Error)
	member := &model.User{Username: "bob", PasswordHash: "x", DisplayName: "bob", RoleID: memberRole.ID, Status: 1}
	require.NoError(t, e.db.Create(member).Error)
	team := &model.Team{Name: "platform-team", DisplayName: "平台组", OrgID: teamOrgID(31)}
	require.NoError(t, e.db.Create(team).Error)
	require.NoError(t, e.db.Create(&model.TeamMember{TeamID: team.ID, UserID: member.ID, Role: "member"}).Error)
	org := &model.Organization{Name: "acme", DisplayName: "云启智能", Status: 1}
	require.NoError(t, e.db.Create(org).Error)
	require.NoError(t, e.db.Create(&model.OrgMember{OrgID: org.ID, UserID: member.ID, Role: "member"}).Error)

	permissionsRoute := func(teamRepo *repository.TeamRepo, orgRepo *repository.OrgRepo) {
		e.router.GET("/admin/api/auth/permissions",
			JWTAuthMiddlewareWithRevocation(revocationTestCfg, e.db, e.cp, e.rdb),
			GetPermissionsHandlerWith(repository.NewRoleRepo(e.db), nil, teamRepo, orgRepo))
	}
	ask := func(token string) map[string]any {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/api/auth/permissions", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		e.router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Data map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		return resp.Data
	}

	permissionsRoute(repository.NewTeamRepo(e.db), repository.NewOrgRepo(e.db))

	memberToken, err := GenerateToken(member, model.RoleMember, team.ID, org.ID, "member", revocationTestCfg, e.cp)
	require.NoError(t, err)
	data := ask(memberToken)
	assert.Equal(t, float64(team.ID), data["team_id"])
	assert.Equal(t, "平台组", data["team_name"])
	assert.Equal(t, float64(org.ID), data["org_id"])
	assert.Equal(t, "云启智能", data["org_name"])

	// No team and no organization: the ids say so, the names are empty.
	data = ask(e.session)
	assert.Zero(t, data["team_id"])
	assert.Empty(t, data["team_name"])
	assert.Zero(t, data["org_id"])
	assert.Empty(t, data["org_name"])
}

// teamOrgID is for the OrgID column of a team fixture. It is not ptrInt64:
// the commercial overlay adds a helper of that name to this package.
func teamOrgID(v int64) *int64 { return &v }

// Without the name lookups (handler-level wiring, older tests) the ids are
// still reported: the scope is known even when the name is not.
func TestPermissions_IdsWithoutNameLookups(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)
	require.NoError(t, e.db.AutoMigrate(&model.Team{}, &model.TeamMember{}, &model.Organization{}, &model.OrgMember{}, &model.RolePermission{}))
	memberRole := model.Role{Name: model.RoleMember}
	require.NoError(t, e.db.Create(&memberRole).Error)
	member := &model.User{Username: "carol", PasswordHash: "x", DisplayName: "carol", RoleID: memberRole.ID, Status: 1}
	require.NoError(t, e.db.Create(member).Error)
	team := &model.Team{Name: "solo-team", DisplayName: "独立组", OrgID: teamOrgID(32)}
	require.NoError(t, e.db.Create(team).Error)
	require.NoError(t, e.db.Create(&model.TeamMember{TeamID: team.ID, UserID: member.ID, Role: "member"}).Error)
	e.router.GET("/admin/api/auth/permissions",
		JWTAuthMiddlewareWithRevocation(revocationTestCfg, e.db, e.cp, e.rdb),
		GetPermissionsHandler(repository.NewRoleRepo(e.db), nil))

	token, err := GenerateToken(member, model.RoleMember, team.ID, 0, "", revocationTestCfg, e.cp)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/api/auth/permissions", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	e.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp struct {
		Data struct {
			TeamID   int64  `json:"team_id"`
			TeamName string `json:"team_name"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, team.ID, resp.Data.TeamID)
	assert.Empty(t, resp.Data.TeamName)
}

// The login response carries the team as well, the same fields /auth/permissions
// reports: the console reads the scope from whichever of the two created the
// session, so both have to say.
func TestLogin_ResponseCarriesTheTeam(t *testing.T) {
	t.Parallel()
	e := newRevocationEnv(t)
	require.NoError(t, e.db.AutoMigrate(&model.Team{}, &model.TeamMember{}, &model.Organization{}, &model.OrgMember{}, &model.RolePermission{}))
	memberRole := model.Role{Name: model.RoleMember}
	require.NoError(t, e.db.Create(&memberRole).Error)
	member := &model.User{Username: "dave", PasswordHash: e.user.PasswordHash, DisplayName: "dave", RoleID: memberRole.ID, Status: 1}
	require.NoError(t, e.db.Create(member).Error)
	team := &model.Team{Name: "login-team", DisplayName: "登录组", OrgID: teamOrgID(33)}
	require.NoError(t, e.db.Create(team).Error)
	require.NoError(t, e.db.Create(&model.TeamMember{TeamID: team.ID, UserID: member.ID, Role: "member"}).Error)
	org := &model.Organization{Name: "login-org", DisplayName: "登录组织", Status: 1}
	require.NoError(t, e.db.Create(org).Error)
	require.NoError(t, e.db.Create(&model.OrgMember{OrgID: org.ID, UserID: member.ID, Role: "member"}).Error)

	e.router.POST("/admin/api/auth/login", LoginHandler(
		repository.NewUserRepo(e.db), repository.NewTeamRepo(e.db), repository.NewRoleRepo(e.db),
		repository.NewOrgRepo(e.db), revocationTestCfg, nil, e.cp, nil, nil))

	as := func(username string) map[string]any {
		w := httptest.NewRecorder()
		body, err := json.Marshal(map[string]any{"username": username, "password": "old-pass-1234"})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/admin/api/auth/login", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		e.router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Data struct {
				User map[string]any `json:"user"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		return resp.Data.User
	}

	user := as("dave")
	assert.Equal(t, float64(team.ID), user["team_id"])
	assert.Equal(t, "登录组", user["team_name"])
	assert.Equal(t, "登录组织", user["org_name"])

	// The platform admin belongs to no team: 0 and no name, never another user's.
	user = as("alice")
	assert.Zero(t, user["team_id"])
	assert.Empty(t, user["team_name"])
}
