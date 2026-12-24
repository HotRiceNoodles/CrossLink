package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/crosslink/internal/captcha"
	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/license"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

const bcryptCost = 12

// loginResult holds the resolved data needed to complete a login (password or SSO).
type loginResult struct {
	Token       string
	RoleName    string
	TeamID      int64
	TeamName    string
	OrgID       int64
	OrgName     string
	OrgRole     string
	UsageScope  string
	Permissions []string
	Tier        string
}

// ErrOrgDisabled：用户所属组织已停用（resolveLoginResponse 返回；登录/改密换发 token 前拒绝）
var ErrOrgDisabled = errors.New("organization disabled")

// resolveLoginResponse resolves role, team, org, generates a JWT token, and
// builds the common login response. Shared by LoginHandler, ChangeForcedPasswordHandler,
// and SSO callback.
func resolveLoginResponse(c *gin.Context, user *model.User,
	roleRepo *repository.RoleRepo, teamRepo *repository.TeamRepo, orgRepo *repository.OrgRepo,
	cfg config.AdminConfig, cp crypto.CryptoProvider,
) (*loginResult, error) {
	// Resolve role name
	role, _ := roleRepo.GetByID(c.Request.Context(), user.RoleID)
	roleName := ""
	if role != nil {
		roleName = role.Name
	}

	// Resolve team ID for JWT claim (skip for admin)
	var teamID int64
	var teamName string
	if roleName != model.RoleAdmin {
		teams, _ := teamRepo.ListByUserID(c.Request.Context(), user.ID)
		if len(teams) > 0 {
			teamID = teams[0].ID
			teamName = teams[0].DisplayName
			if teamName == "" {
				teamName = teams[0].Name
			}
		}
	}

	// Resolve org membership for JWT claim (skip for admin)
	var orgID int64
	var orgRole string
	var orgName string
	if orgRepo != nil && roleName != model.RoleAdmin {
		member, err := orgRepo.GetMemberByUserID(c.Request.Context(), user.ID)
		if err == nil && member != nil {
			orgID = member.OrgID
			orgRole = member.Role
			org, err := orgRepo.GetByID(c.Request.Context(), orgID)
			if err == nil && org != nil {
				/* 租户停用强制点（登录）：停用租户的用户拒绝登录（403 语义经 ErrOrgDisabled 上抛） */
				if org.Status != 1 {
					return nil, ErrOrgDisabled
				}
				orgName = org.DisplayName
			}
		}
	}

	token, err := GenerateToken(user, roleName, teamID, orgID, orgRole, cfg, cp)
	if err != nil {
		return nil, err
	}

	dbActions, _ := roleRepo.GetPermissions(c.Request.Context(), user.RoleID)
	perms := license.EffectiveActions(dbActions)

	return &loginResult{
		Token:       token,
		RoleName:    roleName,
		TeamID:      teamID,
		TeamName:    teamName,
		OrgID:       orgID,
		OrgName:     orgName,
		OrgRole:     orgRole,
		UsageScope:  UsageScopeOf(roleName, orgID, teamID, heldActions(dbActions)),
		Permissions: perms,
		Tier:        license.G().CurrentTier(),
	}, nil
}

type Claims struct {
	UserID      int64  `json:"user_id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name,omitempty"` // 刷新后 /auth/permissions 不含用户信息，前端从 JWT 恢复展示名（2026-11-09）
	RoleID      int64  `json:"role_id"`
	RoleName    string `json:"role_name"`
	TeamID      int64  `json:"team_id,omitempty"`
	OrgID       int64  `json:"org_id,omitempty"`
	OrgRole     string `json:"org_role,omitempty"`
	// TokenVersion mirrors users.token_version at issue time; a token whose
	// version no longer matches the user's row has been revoked (audit #15).
	// Absent on tokens minted before the field existed — they read as 0, the
	// column default, and stay valid until they expire.
	TokenVersion int `json:"tv,omitempty"`
	jwt.RegisteredClaims
}

func GenerateToken(user *model.User, roleName string, teamID int64, orgID int64, orgRole string, cfg config.AdminConfig, cp crypto.CryptoProvider) (string, error) {
	// SessionID (jti): fresh 256-bit random PER LOGIN. Without it two
	// logins in the same second mint byte-identical JWTs (same claims, same
	// iat, same signature), which collapses "session" identity for anything
	// bound to the token — notably the B5 sensitive-op re-authentication,
	// which binds its tokens to the issuing session via this ID.
	sid := make([]byte, 32)
	if _, err := rand.Read(sid); err != nil {
		return "", fmt.Errorf("generate session id: %w", err)
	}
	return generateTokenWithSessionID(user, roleName, teamID, orgID, orgRole, hex.EncodeToString(sid), cfg, cp)
}

// generateTokenWithSessionID signs a token carrying an EXPLICIT session
// identity. The auto-refresh path reuses the CURRENT login's jti so a
// session keeps one stable identity across refreshes — only a NEW login
// mints a new jti. Without this, a re-auth token issued just before a
// refresh would die when the browser adopts the refreshed cookie (new jti)
// and the next sensitive write fails binding.
func generateTokenWithSessionID(user *model.User, roleName string, teamID int64, orgID int64, orgRole string, sessionID string, cfg config.AdminConfig, cp crypto.CryptoProvider) (string, error) {
	expiry := time.Duration(cfg.TokenExpiry) * time.Hour
	claims := Claims{
		UserID:       user.ID,
		Username:     user.Username,
		DisplayName:  user.DisplayName,
		RoleID:       user.RoleID,
		RoleName:     roleName,
		TeamID:       teamID,
		OrgID:        orgID,
		OrgRole:      orgRole,
		TokenVersion: user.TokenVersion,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        sessionID,
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(expiry)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			Issuer:    "crosslink",
		},
	}
	token := jwt.NewWithClaims(cp.JWTSigningMethod(), claims)
	return token.SignedString([]byte(cfg.JWTSecret))
}

func JWTAuthMiddleware(cfg config.AdminConfig, db *gorm.DB, cp crypto.CryptoProvider) gin.HandlerFunc {
	return JWTAuthMiddlewareWithRevocation(cfg, db, cp, nil)
}

// adminToken returns the admin credential a request presents: the admin_token
// cookie first, then the Authorization header. A browser request made from the
// logged-in page therefore authenticates as the cookie whatever bearer it
// carries — logout resolves the session to revoke by the same rule.
func adminToken(c *gin.Context) string {
	if tokenStr, _ := c.Cookie("admin_token"); tokenStr != "" {
		return tokenStr
	}
	auth := c.GetHeader("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimPrefix(auth, "Bearer ")
	}
	return auth
}

// JWTAuthMiddlewareWithRevocation is JWTAuthMiddleware plus server-side
// session revocation (audit #15 — logout used to only clear the cookie, and
// nothing on the server ever invalidated a token):
//
//   - users.token_version: bumping the row (password change, privilege loss,
//     disablement) revokes every token issued to that user before the bump,
//     including the copies the near-expiry auto-refresh keeps alive;
//   - a Redis denylist keyed by session id (jti) for single-session logout.
//     The auto-refresh reuses the jti, so a refreshed copy stays revoked.
//
// rdb == nil disables the denylist only; the version check always applies.
func JWTAuthMiddlewareWithRevocation(cfg config.AdminConfig, db *gorm.DB, cp crypto.CryptoProvider, rdb *redis.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		tokenStr := adminToken(c)
		if tokenStr == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing authorization header"})
			return
		}

		claims := &Claims{}
		token, err := jwt.ParseWithClaims(tokenStr, claims, func(t *jwt.Token) (any, error) {
			switch t.Method.Alg() {
			case "HS256", "HS384", "HS512", "HMACSM3":
			default:
				return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
			}
			return []byte(cfg.JWTSecret), nil
		})
		if err != nil || !token.Valid {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
			return
		}

		if rdb != nil {
			// A token without a session id cannot be revoked individually.
			// Every token minted today carries one, so with revocation enabled
			// the pre-jti leftovers must re-login.
			if claims.ID == "" {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "session expired, please re-login"})
				return
			}
			if sessionIsRevoked(c.Request.Context(), rdb, claims.ID) {
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "session revoked"})
				return
			}
		}

		// Always resolve fresh role and status from DB
		roleID := claims.RoleID
		roleName := claims.RoleName
		userStatus := int16(1)
		forcePasswordChange := false
		passwordHash := ""
		tokenVersion := 0 // a failed lookup reads as version 0: non-zero-claim tokens then fail closed below
		if db != nil {
			var user model.User
			err := db.WithContext(c.Request.Context()).Select("role_id", "status", "force_password_change", "password_hash", "token_version").First(&user, claims.UserID).Error
			switch {
			case err == nil:
				roleID = user.RoleID
				userStatus = user.Status
				forcePasswordChange = user.ForcePasswordChange
				passwordHash = user.PasswordHash
				tokenVersion = user.TokenVersion
				var role model.Role
				// Audit item 2 (final boundary): the role NAME is authorization
				// data — an unresolvable role (query error OR missing row) must
				// not silently fall back to the token's stale claim. Mark
				// degraded; guards deny business routes on it.
				if roleErr := db.WithContext(c.Request.Context()).Select("name").First(&role, roleID).Error; roleErr != nil {
					roleName = ""
					middleware.MarkAuthPermDegraded(c)
					slog.Warn("admin auth: role lookup failed; action-gated routes degraded", "user_id", claims.UserID, "role_id", roleID, "error", roleErr)
				} else {
					roleName = role.Name
				}
			case errors.Is(err, gorm.ErrRecordNotFound):
				// Audit item 2: account gone (hard- or soft-deleted — the default
				// GORM scope hides soft-deleted rows). Sessions must die with the
				// account; keeping token claims alive here is session revocation
				// bypass for deleted users.
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "account not found"})
				return
			default:
				// Audit item 2: permission data unavailable (DB error, not
				// not-found). Fail CLOSED for action-gated routes via the
				// degraded flag; non-gated endpoints keep serving (a DB hiccup
				// must not lock the whole admin panel, but must not authorize
				// privileged writes on unverified data either).
				middleware.MarkAuthPermDegraded(c)
				slog.Warn("admin auth: user lookup failed; action-gated routes degraded", "user_id", claims.UserID, "error", err)
			}
		}

		// Reject disabled users immediately
		if userStatus == 0 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "account disabled"})
			return
		}

		// A token minted under an older token_version has been revoked — by a
		// password change, a privilege loss, a disablement (audit #15).
		if claims.TokenVersion != tokenVersion {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "session revoked"})
			return
		}

		// M7: resolve team/org membership fresh from DB (admin role has none) so
		// that removing a user from an org/team takes effect on the next request,
		// not when their JWT eventually expires.
		// Audit item 2 (final boundary): NOT-FOUND vs TECHNICAL ERROR are now
		// distinct — no membership is a legitimate state (org context zeroed,
		// request proceeds under the normal org-scope rules); a failed QUERY
		// means the claims' carried team/org scope is unverified and must not
		// authorize anything: mark degraded (business routes deny, self-service
		// stays reachable).
		teamID := claims.TeamID
		orgID := claims.OrgID
		orgRole := claims.OrgRole
		if roleName != model.RoleAdmin {
			var tm model.TeamMember
			if err := db.WithContext(c.Request.Context()).Select("team_id").Where("user_id = ?", claims.UserID).First(&tm).Error; err == nil {
				teamID = tm.TeamID
			} else if errors.Is(err, gorm.ErrRecordNotFound) {
				teamID = 0
			} else {
				middleware.MarkAuthPermDegraded(c)
				slog.Warn("admin auth: team membership lookup failed; action-gated routes degraded", "user_id", claims.UserID, "error", err)
			}
			var om model.OrgMember
			if err := db.WithContext(c.Request.Context()).Select("org_id", "role").Where("user_id = ?", claims.UserID).First(&om).Error; err == nil {
				orgID = om.OrgID
				orgRole = om.Role
			} else if errors.Is(err, gorm.ErrRecordNotFound) {
				orgID = 0
				orgRole = ""
			} else {
				middleware.MarkAuthPermDegraded(c)
				slog.Warn("admin auth: org membership lookup failed; action-gated routes degraded", "user_id", claims.UserID, "error", err)
			}
		}

		// 租户停用强制点（管理面）：成员身份解析出的 org 已停用 → 拒绝该请求。
		// Audit item 2 (final boundary): 状态查询的技术性失败同样标记降级——
		// 停用状态无法核实时不得按“未停用”放行业务面（自助接口不受影响）。
		// 平台 admin（orgID=0）不受影响——平台上下文不属于任何租户。
		if orgID != 0 {
			var orgStatus struct{ Status int16 }
			if err := db.WithContext(c.Request.Context()).Select("status").Table("organizations").Where("id = ?", orgID).Scan(&orgStatus).Error; err != nil {
				middleware.MarkAuthPermDegraded(c)
				slog.Warn("admin auth: org status lookup failed; action-gated routes degraded", "org_id", orgID, "error", err)
			} else if orgStatus.Status != 1 {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "organization disabled", "error_code": "org_disabled"})
				return
			}
		}

		c.Set("user_id", claims.UserID)
		c.Set("session_id", claims.ID) // jti: per-login session identity (B5 re-auth binding)
		// Reported by /auth/permissions: the browser keeps a copy of this flag
		// that outlives a reload and can go stale.
		c.Set("force_password_change", forcePasswordChange)
		// Session fingerprint for sensitive-op re-auth (B5): derived from the
		// credential THIS middleware actually verified (tokenStr — cookie
		// first, else the Authorization bearer), NEVER from an unverified
		// header. Cookie-only logins with legacy tokens (no jti) otherwise
		// all hash the same empty Authorization string and could share
		// re-auth tokens; and a valid cookie plus an arbitrary Authorization
		// header must not shift the identity to that header's value.
		if claims.ID != "" {
			c.Set("session_fingerprint", "jti:"+claims.ID)
		} else {
			sum := sha256.Sum256([]byte(tokenStr))
			c.Set("session_fingerprint", "cred:"+hex.EncodeToString(sum[:]))
		}
		c.Set("username", claims.Username)
		c.Set("role_id", roleID)
		c.Set("role_name", roleName)
		c.Set("team_id", teamID)
		c.Set("org_id", orgID)
		c.Set("org_role", orgRole)

		// Force password change: only allow self-service auth endpoints.
		// SSO users (empty password_hash) skip this check — they cannot change password.
		if forcePasswordChange && passwordHash != "" {
			path := c.Request.URL.Path
			allowed := path == "/admin/api/auth/change-forced-password" ||
				path == "/admin/api/auth/permissions" ||
				path == "/admin/api/user/preferences"
			if !allowed {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
					"error": "password change required",
					"code":  "force_password_change",
				})
				return
			}
		}

		// Enforce absolute maximum session lifetime (7 days)
		if claims.IssuedAt != nil && time.Since(claims.IssuedAt.Time) > 7*24*time.Hour {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "session expired, please re-login"})
			return
		}

		// Auto-refresh token if expiring within 5 minutes. The refreshed
		// token KEEPS the current login's jti: the session identity is
		// stable across refreshes (only a new login mints a new one), so
		// re-auth tokens issued before the refresh stay consumable after
		// the browser adopts the refreshed cookie. Legacy tokens (no jti)
		// are UPGRADED with a fresh jti at refresh — their credential
		// rotates anyway, and from then on they enjoy the stable identity.
		if claims.ExpiresAt != nil && time.Until(claims.ExpiresAt.Time) < 5*time.Minute {
			u := &model.User{ID: claims.UserID, Username: claims.Username, RoleID: roleID, TokenVersion: claims.TokenVersion}
			var newToken string
			var err error
			if claims.ID == "" {
				newToken, err = GenerateToken(u, roleName, teamID, orgID, orgRole, cfg, cp)
			} else {
				newToken, err = generateTokenWithSessionID(u, roleName, teamID, orgID, orgRole, claims.ID, cfg, cp)
			}
			if err == nil {
				c.Header("X-Token-Refresh", newToken)
				c.SetCookie("admin_token", newToken, cfg.TokenExpiry*3600, "/", "", middleware.CookieSecure(c), true)
			}
		}

		c.Next()
	}
}

// dummyHash stands in for the stored hash when there is none to compare
// against (an unknown username). It is generated at the working cost: a
// cut-price stand-in made "no such user" answer measurably faster than
// "wrong password" (audit #32).
var dummyHash = func() []byte {
	h, err := bcrypt.GenerateFromPassword([]byte("timing-equalizer"), bcryptCost)
	if err != nil {
		// Unreachable for a short password and a valid cost; keep a
		// well-formed hash rather than none.
		return []byte("$2a$12$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	}
	return h
}()

func LoginHandler(userRepo *repository.UserRepo, teamRepo *repository.TeamRepo, roleRepo *repository.RoleRepo, orgRepo *repository.OrgRepo, cfg config.AdminConfig, auditSvc *service.AuditService, cp crypto.CryptoProvider, gate *captcha.Gate, readiness *ReadinessChecker) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input struct {
			Username      string         `json:"username" binding:"required"`
			Password      string         `json:"password" binding:"required"`
			CaptchaID     string         `json:"captcha_id"`
			CaptchaAnswer captcha.Answer `json:"captcha_answer"`
		}
		if err := c.ShouldBindJSON(&input); err != nil {
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "invalid request")
			return
		}

		ip := c.ClientIP()

		// Resolve user once (also needed to evaluate device-trust waiver).
		user, _ := userRepo.GetByUsername(c.Request.Context(), input.Username)

		// --- Captcha gate: when enabled, credentials are only checked after
		// the captcha is satisfied (solved this request or trust-waived). An
		// unsatisfied gate returns captcha_required uniformly — never revealing
		// whether the username exists (anti-enumeration). The gate also closes
		// for one account whose password is being guessed from many addresses
		// at once (loginUnderStepUp), with the switch off for everyone else. ---
		stepUp := loginUnderStepUp(c, gate, input.Username)
		if gate != nil && (gate.Enabled() || stepUp) {
			satisfied := false
			if input.CaptchaID != "" {
				pass, _ := gate.Verify(c.Request.Context(), input.CaptchaID, ip, input.CaptchaAnswer)
				satisfied = pass
			}
			if !satisfied && user != nil {
				trustCookie, _ := c.Cookie(captcha.TrustCookieName)
				satisfied = gate.WaivedByTrust(trustCookie, user.ID, ip)
			}
			if !satisfied {
				errorResp(c, http.StatusBadRequest, "captcha_required", "captcha required")
				return
			}
		}

		if user == nil {
			// Unknown username: run the password verification a wrong
			// password would run, against the stand-in hash, so the response
			// time does not reveal which accounts exist.
			verifyPassword(input.Password, string(dummyHash))
			if auditSvc != nil {
				auditSvc.Log(&model.AuditLog{
					UserID:       0,
					Username:     input.Username,
					Action:       "auth:login_failed",
					ResourceType: "auth",
					ResourceID:   "0",
					ResourceName: input.Username,
					Detail:       service.AuditDetail(map[string]any{"method": "password", "reason": "user_not_found"}),
					IPAddress:    ip,
					UserAgent:    c.Request.UserAgent(),
					Status:       "failure",
					CreatedAt:    time.Now().UTC(),
				})
			}
			errorResp(c, http.StatusUnauthorized, ErrInvalidCredentials, "invalid credentials")
			return
		}

		if !verifyPassword(input.Password, user.PasswordHash) {
			if auditSvc != nil {
				auditSvc.Log(&model.AuditLog{
					UserID:       user.ID,
					Username:     user.Username,
					Action:       "auth:login_failed",
					ResourceType: "auth",
					ResourceID:   fmt.Sprintf("%d", user.ID),
					ResourceName: user.Username,
					Detail:       service.AuditDetail(map[string]any{"method": "password", "reason": "invalid_password"}),
					IPAddress:    c.ClientIP(),
					UserAgent:    c.Request.UserAgent(),
					Status:       "failure",
					CreatedAt:    time.Now().UTC(),
				})
			}
			errorResp(c, http.StatusUnauthorized, ErrInvalidCredentials, "invalid credentials")
			return
		}

		// Upgrade legacy SHA-256 hash to bcrypt on first login
		if isLegacyHash(user.PasswordHash) {
			newHash, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcryptCost)
			if err != nil {
				slog.Warn("bcrypt upgrade failed for legacy hash", "error", err)
			} else {
				user.PasswordHash = string(newHash)
				userRepo.Update(c.Request.Context(), user)
			}
		}

		result, err := resolveLoginResponse(c, user, roleRepo, teamRepo, orgRepo, cfg, cp)
		if err != nil {
			if errors.Is(err, ErrOrgDisabled) {
				if auditSvc != nil {
					auditSvc.LogFailure(c, "auth:login_failed", "auth", user.Username, user.Username, service.AuditDetail(map[string]any{"method": "password", "reason": "org_disabled"}))
				}
				c.JSON(http.StatusForbidden, gin.H{"error": "organization disabled", "error_code": "org_disabled"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate token"})
			return
		}

		// Update last login
		now := time.Now()
		user.LastLoginAt = &now
		userRepo.Update(c.Request.Context(), user)

		// Audit: login success
		if auditSvc != nil {
			auditSvc.Log(&model.AuditLog{
				UserID:       user.ID,
				Username:     user.Username,
				Action:       "auth:login",
				ResourceType: "auth",
				ResourceID:   fmt.Sprintf("%d", user.ID),
				ResourceName: user.Username,
				Detail:       service.AuditDetail(map[string]any{"method": "password", "role": result.RoleName}),
				IPAddress:    c.ClientIP(),
				UserAgent:    c.Request.UserAgent(),
				Status:       "success",
				CreatedAt:    time.Now().UTC(),
			})
		}

		// Set httpOnly cookie
		c.SetCookie("admin_token", result.Token, cfg.TokenExpiry*3600, "/", "", middleware.CookieSecure(c), true)

		// Set device-memory trust cookie so future logins skip the captcha —
		// also for a device that cleared the step-up.
		if gate != nil && (gate.Enabled() || stepUp) {
			if trust := gate.IssueTrustCookie(user.ID, ip); trust != "" {
				maxAge := 0
				if d := gate.TrustMaxAgeSeconds(); d > 0 {
					maxAge = d
				}
				c.SetCookie(captcha.TrustCookieName, trust, maxAge, "/", "", middleware.CookieSecure(c), true)
			}
		}

		c.JSON(http.StatusOK, gin.H{
			"data": gin.H{
				"token": result.Token,
				"user": gin.H{
					"id":                    user.ID,
					"username":              user.Username,
					"display_name":          user.DisplayName,
					"role_id":               user.RoleID,
					"role_name":             result.RoleName,
					"org_id":                result.OrgID,
					"org_name":              result.OrgName,
					"org_role":              result.OrgRole,
					"team_id":               result.TeamID,
					"team_name":             result.TeamName,
					"usage_scope":           result.UsageScope,
					"force_password_change": user.ForcePasswordChange,
				},
				"permissions":  result.Permissions,
				"tier":         result.Tier,
				"setup_needed": readiness != nil && readiness.SetupNeeded(c.Request.Context()),
			},
		})
	}
}

// verifyPassword reports whether password matches a stored hash. A failure
// always costs two bcrypt comparisons at bcryptCost, whatever the row holds,
// so a caller cannot tell from the timing which step failed.
func verifyPassword(password, hash string) bool {
	legacy := isLegacyHash(hash)
	// A legacy SHA-256 row is not a bcrypt hash; comparing against it
	// returns at once. The stand-in keeps that step at full price.
	stored := dummyHash
	if !legacy {
		stored = []byte(hash)
	}
	matched := bcrypt.CompareHashAndPassword(stored, []byte(password)) == nil
	if matched && !legacy {
		return true
	}
	bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
	if !legacy {
		return false
	}
	h := sha256.Sum256([]byte(password))
	return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(h[:])), []byte(hash)) == 1
}

func isLegacyHash(hash string) bool {
	return len(hash) == 64 && !strings.HasPrefix(hash, "$2")
}

// maxPasswordBytes is all bcrypt hashes; the rest of a longer password is
// ignored, so it only looks longer.
const maxPasswordBytes = 72

// PasswordTooLong reports whether a password is longer than bcrypt hashes.
// The guard binary's own change handler asks the same question.
func PasswordTooLong(password string) bool {
	return len(password) > maxPasswordBytes
}

const passwordCharset = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789!@#$%^&*"

func GenerateRandomPassword() (string, error) {
	b := make([]byte, 16)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(passwordCharset))))
		if err != nil {
			return "", fmt.Errorf("crypto/rand unavailable: %w", err)
		}
		b[i] = passwordCharset[n.Int64()]
	}
	return string(b), nil
}

// Context helpers for downstream handlers

func GetUserID(c *gin.Context) int64 {
	id, _ := c.Get("user_id")
	if v, ok := id.(int64); ok {
		return v
	}
	return 0
}

func GetRoleID(c *gin.Context) int64 {
	id, _ := c.Get("role_id")
	if v, ok := id.(int64); ok {
		return v
	}
	return 0
}

func GetRoleName(c *gin.Context) string {
	name, _ := c.Get("role_name")
	if v, ok := name.(string); ok {
		return v
	}
	return ""
}

func GetUserRole(c *gin.Context) string {
	return GetRoleName(c)
}

func GetTeamID(c *gin.Context) int64 {
	id, _ := c.Get("team_id")
	if v, ok := id.(int64); ok {
		return v
	}
	return 0
}

func GetOrgID(c *gin.Context) int64 {
	if v, ok := c.Get("org_id"); ok {
		if id, ok := v.(int64); ok {
			return id
		}
	}
	return 0
}

func GetOrgRole(c *gin.Context) string {
	if v, ok := c.Get("org_role"); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func IsAdmin(c *gin.Context) bool {
	return GetRoleName(c) == model.RoleAdmin
}

// IsOrgAdmin returns true if the current user has the org_admin role.
func IsOrgAdmin(c *gin.Context) bool {
	return GetRoleName(c) == model.RoleOrgAdmin
}

// IsSummaryViewer returns true for the caller holding the built-in summary-viewer
// role. It reads the whole of its organization like an org admin does — and
// only through the actions granted to it, which are the aggregate ones.
func IsSummaryViewer(c *gin.Context) bool {
	return GetRoleName(c) == model.RoleSummaryViewer
}

// SeesWholeOrg returns true for a caller who is not held to one team's rows:
// the org admin and the summary viewer, who read every row of their
// organization, and the platform admin, who reads every organization's. On a
// route gated by an aggregate action it also covers a caller who reads
// aggregates and no rows (middleware.NoteAggregateRoute). It is
// about which rows are read. Which costs are read is IsAdmin alone — an org
// admin reads the whole org on the customer-billable basis.
func SeesWholeOrg(c *gin.Context) bool {
	return IsAdmin(c) || readsOwnWholeOrg(c)
}

// readsOwnWholeOrg is the part of the whole-org scope that needs an
// organization to read across: the org admin and the summary viewer read
// across theirs whenever they have one, and so does — on a route gated by an
// aggregate action — a caller who reads aggregates and no rows
// (middleware.NoteAggregateRoute). An aggregate reader with no organization is
// held to the team like any member: a single-tenant instance has none, and
// there the team's share is all a role without usage:list ever read.
func readsOwnWholeOrg(c *gin.Context) bool {
	if IsOrgAdmin(c) || IsSummaryViewer(c) {
		return true
	}
	return middleware.AggregateReader(c) && GetOrgID(c) > 0
}

// ReadsWholeOrg reports whether the caller reads across a whole organization
// on a surface that scopes by GetOrgID itself, without applyTeamScope: the
// platform admin everywhere, an org admin, a summary viewer or an aggregate
// reader inside their own organization. One with no organization has no rows
// to scope to, so they read none here — the caller must then take its own
// empty branch, never an unscoped query.
func ReadsWholeOrg(c *gin.Context) bool {
	return IsAdmin(c) || (readsOwnWholeOrg(c) && GetOrgID(c) > 0)
}

// Usage scopes, as /auth/permissions reports them to the console.
const (
	UsageScopeAll  = "all"  // the platform admin: every organization
	UsageScopeOrg  = "org"  // the whole of the caller's organization
	UsageScopeTeam = "team" // the caller's team
	UsageScopeNone = "none" // in no team: nothing to read
)

// UsageScopeOf names the usage a caller reads on the aggregate routes: the
// platform admin's is every organization's; an org admin's, the summary
// viewer's and an aggregate-only reader's is the whole organization; anyone
// else's is the team's, or nothing when in no team. An org admin or a summary
// viewer with no organization reads nothing, as on every route. It is the
// scope of the aggregates only — a route that reads rows (keys, usage rows)
// keeps scoping an aggregate-only reader to the team.
func UsageScopeOf(roleName string, orgID, teamID int64, has func(action string) bool) string {
	orgWide := roleName == model.RoleOrgAdmin || roleName == model.RoleSummaryViewer
	switch {
	case roleName == model.RoleAdmin:
		return UsageScopeAll
	case orgID > 0 && (orgWide || model.ReadsAggregatesOnly(has)):
		return UsageScopeOrg
	case !orgWide && teamID > 0:
		return UsageScopeTeam
	}
	return UsageScopeNone
}

// isAdminUser checks if a user has the admin role by preloaded Role relation.
func isAdminUser(u *model.User) bool {
	return u.Role.ID != 0 && u.Role.Name == model.RoleAdmin
}

// teamNamer and orgNamer narrow what the names need from the repositories.
type teamNamer interface {
	GetByID(ctx context.Context, id int64) (*model.Team, error)
}

type orgNamer interface {
	GetByID(ctx context.Context, id int64) (*model.Organization, error)
}

// GetPermissionsHandler answers GET /auth/permissions without the team and
// organization names; GetPermissionsHandlerWith is the one the server wires.
func GetPermissionsHandler(roleRepo *repository.RoleRepo, readiness *ReadinessChecker) gin.HandlerFunc {
	return GetPermissionsHandlerWith(roleRepo, readiness, nil, nil)
}

// GetPermissionsHandlerWith answers GET /auth/permissions. Beside the actions
// it reports the team and organization the request resolved to. A page reload
// restores the session from this endpoint alone, so it is the one place the
// console can learn which team it is in: team_id 0 means the caller is in no
// team, and the console then says why the usage pages are empty. The
// organization name lets the switcher label the current organization for a
// member, who has no permission to list organizations. Names are left out when
// a lookup fails: the ids still say what the scope is.
func GetPermissionsHandlerWith(roleRepo *repository.RoleRepo, readiness *ReadinessChecker, teamRepo teamNamer, orgRepo orgNamer) gin.HandlerFunc {
	return func(c *gin.Context) {
		roleID := GetRoleID(c)
		dbActions, err := roleRepo.GetPermissions(c.Request.Context(), roleID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get permissions"})
			return
		}
		perms := license.EffectiveActions(dbActions)
		teamID, teamName := GetTeamID(c), ""
		if teamID > 0 && teamRepo != nil {
			if team, err := teamRepo.GetByID(c.Request.Context(), teamID); err == nil && team != nil {
				teamName = team.DisplayName
				if teamName == "" {
					teamName = team.Name
				}
			}
		}
		orgID, orgName := GetOrgID(c), ""
		if orgID > 0 && orgRepo != nil {
			if org, err := orgRepo.GetByID(c.Request.Context(), orgID); err == nil && org != nil {
				orgName = org.DisplayName
				if orgName == "" {
					orgName = org.Name
				}
			}
		}
		c.JSON(http.StatusOK, gin.H{
			"data": gin.H{
				"permissions":           perms,
				"tier":                  license.G().CurrentTier(),
				"setup_needed":          readiness != nil && readiness.SetupNeeded(c.Request.Context()),
				"force_password_change": c.GetBool("force_password_change"),
				"team_id":               teamID,
				"team_name":             teamName,
				"org_id":                orgID,
				"org_name":              orgName,
				"usage_scope":           UsageScopeOf(GetRoleName(c), orgID, teamID, heldActions(dbActions)),
			},
		})
	}
}

// heldActions reads a role's own action list the way the action gates do
// (middleware.NoteAggregateRoute): the usage scope is computed off it, not
// off the list the edition filters.
func heldActions(actions []string) func(string) bool {
	held := make(map[string]bool, len(actions))
	for _, a := range actions {
		held[a] = true
	}
	return func(a string) bool { return held[a] }
}

func LogoutHandler(cfg config.AdminConfig, auditSvc *service.AuditService, rdb *redis.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, username := int64(0), ""
		// Best-effort identity recovery: logout is public (pre-auth), so the
		// acting user comes from the credential being discarded — the cookie a
		// browser sends, or the bearer token of an API client, read the same way
		// the auth middleware reads them. An already-invalid/expired credential
		// still logs the event, just with an empty identity.
		if tokenStr := adminToken(c); tokenStr != "" {
			// Clearing the cookie is not enough — the token itself stays
			// valid until it expires, so the session is denylisted too
			// (audit #15).
			uid, username = revokeSessionOfToken(c.Request.Context(), rdb, cfg, tokenStr)
		}
		if auditSvc != nil {
			auditSvc.Log(&model.AuditLog{
				UserID:       uid,
				Username:     username,
				Action:       "auth:logout",
				ResourceType: "auth",
				ResourceID:   strconv.FormatInt(uid, 10),
				ResourceName: username,
				IPAddress:    c.ClientIP(),
				UserAgent:    c.Request.UserAgent(),
				Status:       "success",
				CreatedAt:    time.Now().UTC(),
			})
		}
		c.SetCookie("admin_token", "", -1, "/", "", middleware.CookieSecure(c), true)
		c.JSON(http.StatusOK, gin.H{"message": "logged out"})
	}
}

// CaptchaIssueHandler issues a fresh CAPTCHA challenge. Public (pre-auth).
// Responses:
//   - 404 captcha_disabled      — gate off, and the account named is not
//     being asked for one either (loginUnderStepUpFor)
//   - 200 {"data":{"trusted":true}} — device already trusted (valid trust
//
// cookie); client should NOT render the slider
//   - 200 {"data":<Challenge>}     — challenge issued; client renders slider
//
// A trust cookie is bound to one user. When the request names who is about to
// sign in (?username=), "trusted" means trusted FOR THAT USER: a device
// remembered for user A is handed a real challenge for user B. Answering
// trusted for B as well left the login demanding a captcha the page, told the
// device was trusted, never rendered. Without a username the cookie alone
// decides, as before. The answer is the same for an unknown username and for
// another user's, so nothing here enumerates accounts.
func CaptchaIssueHandler(gate *captcha.Gate, userRepo *repository.UserRepo, rdb *redis.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		username := strings.TrimSpace(c.Query("username"))
		if gate == nil || (!gate.Enabled() && !loginUnderStepUpFor(gate, rdb, username)) {
			errorResp(c, http.StatusNotFound, "captcha_disabled", "captcha disabled")
			return
		}
		trustCookie, _ := c.Cookie(captcha.TrustCookieName)
		trusted := false
		if username == "" || userRepo == nil {
			trusted = gate.HasValidTrust(trustCookie, c.ClientIP())
		} else if user, err := userRepo.GetByUsername(c.Request.Context(), username); err == nil {
			trusted = gate.WaivedByTrust(trustCookie, user.ID, c.ClientIP())
		}
		if trusted {
			c.JSON(http.StatusOK, gin.H{"data": gin.H{"trusted": true}})
			return
		}
		ch, err := gate.Issue(c.Request.Context(), c.ClientIP(), "login")
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to issue captcha"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": ch})
	}
}

// ChangeForcedPasswordHandler lets a signed-in user replace their own
// password (first-login forced change, or a voluntary change). The CURRENT
// password is required: holding a session proves nothing about knowing the
// password, and without this check a stolen or forged JWT was enough to set
// an attacker-known password and keep the account (audit #24). Same rule as
// the guard binary's handler and the system password change.
func ChangeForcedPasswordHandler(userRepo *repository.UserRepo, roleRepo *repository.RoleRepo, orgRepo *repository.OrgRepo, teamRepo *repository.TeamRepo, cfg config.AdminConfig, auditSvc *service.AuditService, cp crypto.CryptoProvider) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input struct {
			CurrentPassword string `json:"current_password" binding:"required"`
			NewPassword     string `json:"new_password" binding:"required"`
			ConfirmPassword string `json:"confirm_password" binding:"required"`
		}
		if err := c.ShouldBindJSON(&input); err != nil {
			if auditSvc != nil {
				auditSvc.LogFailure(c, "auth:change_forced_password", "auth", "", "", service.AuditDetail(map[string]any{"reason": "invalid_request"}))
			}
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "invalid request")
			return
		}

		if input.NewPassword != input.ConfirmPassword {
			if auditSvc != nil {
				auditSvc.LogFailure(c, "auth:change_forced_password", "auth", "", "", service.AuditDetail(map[string]any{"reason": "password_mismatch"}))
			}
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "passwords do not match")
			return
		}
		// Eight characters, not bytes: three CJK characters are three.
		if utf8.RuneCountInString(input.NewPassword) < 8 {
			if auditSvc != nil {
				auditSvc.LogFailure(c, "auth:change_forced_password", "auth", "", "", service.AuditDetail(map[string]any{"reason": "password_too_short"}))
			}
			errorResp(c, http.StatusBadRequest, ErrInvalidRequest, "password must be at least 8 characters")
			return
		}
		// bcrypt hashes 72 bytes and refuses anything longer.
		if PasswordTooLong(input.NewPassword) {
			if auditSvc != nil {
				auditSvc.LogFailure(c, "auth:change_forced_password", "auth", "", "", service.AuditDetail(map[string]any{"reason": "password_too_long"}))
			}
			errorResp(c, http.StatusBadRequest, ErrPasswordTooLong, "password must be at most 72 bytes")
			return
		}

		userID := GetUserID(c)
		user, err := userRepo.GetByID(c.Request.Context(), userID)
		if err != nil {
			if auditSvc != nil {
				auditSvc.LogFailure(c, "auth:change_forced_password", "auth", fmt.Sprintf("%d", userID), "", service.AuditDetail(map[string]any{"reason": "user_not_found", "error": err.Error()}))
			}
			errorResp(c, http.StatusNotFound, "user_not_found", "user not found")
			return
		}

		// An account provisioned by SSO has no password: nothing to check the
		// current one against, and none to change.
		if user.PasswordHash == "" {
			if auditSvc != nil {
				auditSvc.LogFailure(c, "auth:change_forced_password", "auth", fmt.Sprintf("%d", user.ID), user.Username, service.AuditDetail(map[string]any{"reason": "password_not_set"}))
			}
			errorResp(c, http.StatusBadRequest, ErrPasswordNotSet, "this account signs in through SSO and has no password")
			return
		}

		if !verifyPassword(input.CurrentPassword, user.PasswordHash) {
			if auditSvc != nil {
				auditSvc.LogFailure(c, "auth:change_forced_password", "auth", fmt.Sprintf("%d", user.ID), user.Username, service.AuditDetail(map[string]any{"reason": "wrong_current_password"}))
			}
			errorResp(c, http.StatusForbidden, ErrIncorrectOldPassword, "current password is incorrect")
			return
		}

		// A change must be a new password: the first-login one exists to retire
		// the seeded password (config file, welcome mail).
		if input.NewPassword == input.CurrentPassword {
			if auditSvc != nil {
				auditSvc.LogFailure(c, "auth:change_forced_password", "auth", fmt.Sprintf("%d", user.ID), user.Username, service.AuditDetail(map[string]any{"reason": "password_unchanged"}))
			}
			errorResp(c, http.StatusBadRequest, ErrPasswordUnchanged, "new password must be different from the current password")
			return
		}

		hash, err := bcrypt.GenerateFromPassword([]byte(input.NewPassword), bcryptCost)
		if err != nil {
			if auditSvc != nil {
				auditSvc.LogFailure(c, "auth:change_forced_password", "auth", fmt.Sprintf("%d", user.ID), user.Username, service.AuditDetail(map[string]any{"reason": "hash_failed", "error": err.Error()}))
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to hash password"})
			return
		}

		user.PasswordHash = string(hash)
		user.ForcePasswordChange = false
		// A password change ends every other session of this user: the stored
		// version moves on, so tokens issued before it stop validating
		// (audit #15 / #24). The token minted below carries the new version.
		user.TokenVersion++
		// Only the password's own columns are written. Saving the whole row as
		// it was read — half a second of bcrypt earlier — undid an edit made to
		// the same user in the meantime: a disablement, a role change.
		if err := userRepo.UpdateColumnsByID(c.Request.Context(), user.ID, map[string]any{
			"password_hash":         string(hash),
			"force_password_change": false,
			"token_version":         gorm.Expr("token_version + 1"),
		}); err != nil {
			if auditSvc != nil {
				auditSvc.LogFailure(c, "auth:change_forced_password", "auth", fmt.Sprintf("%d", user.ID), user.Username, service.AuditDetail(map[string]any{"reason": "update_failed", "error": err.Error()}))
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update password"})
			return
		}

		result, err := resolveLoginResponse(c, user, roleRepo, teamRepo, orgRepo, cfg, cp)
		if err != nil {
			if errors.Is(err, ErrOrgDisabled) {
				if auditSvc != nil {
					auditSvc.LogFailure(c, "auth:change_forced_password", "auth", fmt.Sprintf("%d", user.ID), user.Username, service.AuditDetail(map[string]any{"reason": "org_disabled"}))
				}
				c.JSON(http.StatusForbidden, gin.H{"error": "organization disabled", "error_code": "org_disabled"})
				return
			}
			if auditSvc != nil {
				auditSvc.LogFailure(c, "auth:change_forced_password", "auth", fmt.Sprintf("%d", user.ID), user.Username, service.AuditDetail(map[string]any{"reason": "token_generation_failed", "error": err.Error()}))
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate token"})
			return
		}

		c.SetCookie("admin_token", result.Token, cfg.TokenExpiry*3600, "/", "", middleware.CookieSecure(c), true)

		if auditSvc != nil {
			auditSvc.Log(&model.AuditLog{
				UserID:       user.ID,
				Username:     user.Username,
				Action:       "auth:change_forced_password",
				ResourceType: "auth",
				ResourceID:   fmt.Sprintf("%d", user.ID),
				ResourceName: user.Username,
				Detail:       service.AuditDetail(map[string]any{"method": "forced_change"}),
				IPAddress:    c.ClientIP(),
				UserAgent:    c.Request.UserAgent(),
				Status:       "success",
				CreatedAt:    time.Now().UTC(),
			})
		}

		c.JSON(http.StatusOK, gin.H{
			"data": gin.H{
				"token": result.Token,
				"user": gin.H{
					"id":           user.ID,
					"username":     user.Username,
					"display_name": user.DisplayName,
					"role_id":      user.RoleID,
					"role_name":    result.RoleName,
					"org_id":       result.OrgID,
					"org_name":     result.OrgName,
					"org_role":     result.OrgRole,
					"team_id":      result.TeamID,
					"team_name":    result.TeamName,
					"usage_scope":  result.UsageScope,
				},
				"permissions":           result.Permissions,
				"tier":                  result.Tier,
				"force_password_change": false,
			},
		})
	}
}
