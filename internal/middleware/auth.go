package middleware

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// OrgStatusChecker resolves an org's live status for the gateway key path
// (tenant disablement enforcement). OrgCache satisfies it; nil disables the check.
type OrgStatusChecker interface {
	Get(ctx context.Context, orgID int64) *model.Organization
}

// NOTE: This middleware enforces IP-based rate limiting on failed authentication attempts.
// If an IP exceeds the failure threshold, it is blocked before any key validation attempt.
func Auth(authKey string, keySvc *service.KeyService, rdb *redis.Client, policy service.IPPolicy, windowPolicy service.KeyWindowPolicy, orgStatus OrgStatusChecker) gin.HandlerFunc {
	// 租户停用强制点：key 所属 org status != 1 → 403（org 查不到时按限流中间件同策略跳过——
	// 查询失败不等于停用，fail-open 只放宽到「与未配置检查一致」）
	orgDisabled := func(c *gin.Context, key *model.APIKey) bool {
		if orgStatus == nil || key == nil || key.OrgID == nil || *key.OrgID == 0 {
			return false
		}
		org := orgStatus.Get(c.Request.Context(), *key.OrgID)
		return org != nil && org.Status != 1
	}
	denyDisabledOrg := func(c *gin.Context) {
		c.JSON(http.StatusForbidden, gin.H{
			"type":  "error",
			"error": gin.H{"type": "permission_error", "message": "organization is disabled"},
		})
		c.Abort()
	}
	// Time-window admission (docs/design/api-key-time-window-control.md): one
	// seam inside Auth covers every authenticated surface (gateway, usage,
	// RAG, replay). Runs AFTER the IP binding so both admission checks share
	// this position ahead of rate-limit/budget/TPM reservations. nil policy =
	// no restriction (Community default is NoopWindowPolicy).
	denyWindow := func(c *gin.Context, key *model.APIKey, err error) {
		var twe *service.TimeWindowError
		if !errors.As(err, &twe) {
			// Non-conforming policy verdict: fail closed as invalid — an
			// unknown error must never widen admission.
			twe = &service.TimeWindowError{Invalid: true}
		}
		if twe.Invalid {
			RecordTimeWindowDenial("invalid")
			slog.Error("time window policy invalid (fail-closed)",
				"key_id", key.ID, "key_prefix", key.KeyPrefix, "err", err)
			c.JSON(http.StatusForbidden, gin.H{
				"type":  "error",
				"error": gin.H{"type": "time_window_invalid", "message": "api key time-window policy is invalid; contact an administrator"},
			})
			c.Abort()
			return
		}
		RecordTimeWindowDenial("denied")
		msg := "API key is outside its allowed time windows."
		if !twe.NextOpen.IsZero() {
			msg = fmt.Sprintf("API key is outside its allowed time windows. Next open at %s.", FormatWallClock(twe.NextOpen, twe.TZ))
			if wait := time.Until(twe.NextOpen); wait > 0 {
				if wait > 24*time.Hour {
					wait = 24 * time.Hour // cap: extremely long closures must not pin clients
				}
				c.Header("Retry-After", strconv.Itoa(int(wait.Seconds()+0.5)))
			}
		}
		c.JSON(http.StatusForbidden, gin.H{
			"type":  "error",
			"error": gin.H{"type": "time_window_denied", "message": msg},
		})
		c.Abort()
	}
	checkWindow := func(c *gin.Context, key *model.APIKey) bool {
		if windowPolicy == nil {
			return true
		}
		if err := windowPolicy.Check(key, time.Now()); err != nil {
			denyWindow(c, key, err)
			return false
		}
		return true
	}
	return func(c *gin.Context) {
		// IP-based auth-failure blocking is enforced by the AuthFailureLimit
		// middleware (mounted on the gateway group). Failure counting is done
		// solely by RecordAuthFailure below on the failure path.

		// Admin debug replay: the replay handler (internal/admin/debug.go)
		// loopback-calls this same process with a single-use X-Replay-Token
		// minted by MintReplayToken, re-running a logged request as its
		// original key (keys are stored hashed; the plaintext is unrecoverable,
		// so a by-ID path is the only option). The TOKEN is the security
		// boundary — never the source address: behind a same-host reverse proxy
		// (the documented nginx setup) every external client arrives with a
		// loopback RemoteAddr while server.trusted_proxies is unset, so
		// isLocalhost is kept as defense-in-depth only. Key ownership is
		// org-checked at mint time; expiry and status are enforced here so the
		// replay path matches Validate's semantics.
		if token := c.GetHeader("X-Replay-Token"); token != "" && isLocalhost(c.ClientIP()) && keySvc != nil {
			if keyID, ok := redeemReplayToken(token); ok {
				key, err := keySvc.GetByID(c.Request.Context(), 0, keyID)
				if err == nil && key != nil && key.Status == 1 &&
					(key.ExpiresAt == nil || key.ExpiresAt.After(time.Now())) {
					if orgDisabled(c, key) {
						denyDisabledOrg(c)
						return
					}
					// IP binding applies here exactly as on the normal path
					// (audit #14): the replay runs from the gateway host, an
					// address an IP-bound key was never allowed from, so such a
					// key is refused instead of being usable through the debug
					// surface. nil policy (Noop in Community) changes nothing.
					if policy != nil {
						if err := policy.Check(key, c.ClientIP(), ParseAcceptLang(c.GetHeader("Accept-Language"))); err != nil {
							c.JSON(http.StatusForbidden, gin.H{
								"type":  "error",
								"error": gin.H{"type": "permission_error", "message": "forbidden"},
							})
							c.Abort()
							return
						}
					}
					// Replay is a re-run as the original key: the window
					// verdict must match the normal path (deny is deny, even
					// for the debug replay surface).
					if !checkWindow(c, key) {
						return
					}
					c.Set("api_key", key)
					c.Set("api_key_id", key.ID)
					c.Set("team_id", key.TeamID)
					c.Next()
					return
				}
			}
		}

		apiKey := extractAPIKey(c)
		if apiKey == "" {
			c.JSON(http.StatusUnauthorized, gin.H{
				"type":  "error",
				"error": gin.H{"type": "authentication_error", "message": "x-api-key header is required"},
			})
			c.Abort()
			return
		}

		// Try database key validation
		if keySvc != nil {
			key, err := keySvc.Validate(c.Request.Context(), apiKey)
			if err == nil && key != nil {
				if orgDisabled(c, key) {
					denyDisabledOrg(c)
					return
				}
				c.Set("api_key", key)
				c.Set("api_key_id", key.ID)
				// IP binding (Pro/Enterprise). NoopPolicy in Community is a no-op.
				if policy != nil {
					if err := policy.Check(key, c.ClientIP(), ParseAcceptLang(c.GetHeader("Accept-Language"))); err != nil {
						allowedCount := 0
						if len(key.AllowedIPs) > 0 {
							var ips []string
							if json.Unmarshal(key.AllowedIPs, &ips) == nil {
								allowedCount = len(ips)
							}
						}
						slog.Warn("ip binding denied",
							"key_id", key.ID, "key_prefix", key.KeyPrefix,
							"client_ip", c.ClientIP(), "allowed_count", allowedCount)
						c.JSON(http.StatusForbidden, gin.H{
							"type":  "error",
							"error": gin.H{"type": "permission_error", "message": "forbidden"},
						})
						c.Abort()
						return
					}
				}
				if !checkWindow(c, key) {
					return
				}
				ClearAuthFailures(rdb, c.ClientIP(), "")
				c.Next()
				return
			}
			if errors.Is(err, service.ErrAuthUnavailable) {
				// Authentication BACKEND failure (DB unreachable / query error)
				// — NOT a credential verdict. Answer temporary-unavailable so
				// clients retry, and never record an auth failure: a valid key
				// must recover automatically once the backend returns instead
				// of being IP-locked for the failure window.
				c.Header("Retry-After", "2")
				c.JSON(http.StatusServiceUnavailable, gin.H{
					"type":  "error",
					"error": gin.H{"type": "api_error", "message": "authentication temporarily unavailable, retry"},
				})
				c.Abort()
				return
			}
			if errors.Is(err, service.ErrKeyExpired) {
				c.JSON(http.StatusForbidden, gin.H{
					"type":  "error",
					"error": gin.H{"type": "permission_error", "message": "api key has expired"},
				})
				c.Abort()
				return
			}
		}

		// Fallback to config auth key
		// NOTE: The config auth key has no expiration or disable mechanism.
		// If compromised, restart the server with a new config.
		// Warning: this key bypasses all API key-level restrictions.
		if authKey != "" && subtle.ConstantTimeCompare([]byte(apiKey), []byte(authKey)) == 1 {
			slog.Warn("gateway request authenticated via config auth key (not a database key); consider migrating to database-managed API keys", "ip", c.ClientIP())
			ClearAuthFailures(rdb, c.ClientIP(), "")
			c.Next()
			return
		}

		RecordAuthFailure(rdb, c.ClientIP(), 15*time.Minute, "")
		c.JSON(http.StatusUnauthorized, gin.H{
			"type":  "error",
			"error": gin.H{"type": "authentication_error", "message": "invalid api key"},
		})
		c.Abort()
	}
}

// FormatWallClock renders t in the named IANA zone (falling back to UTC when
// the zone is empty or unresolvable) so time-window denials name the next
// opening instant in the key holder's own wall clock.
func FormatWallClock(t time.Time, tz string) string {
	if tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return t.In(loc).Format(time.RFC3339)
		}
	}
	return t.UTC().Format(time.RFC3339)
}

// ParseAcceptLang maps an Accept-Language header to a template locale.
// Returns "zh-CN" for any header containing "zh", otherwise "en".
// Empty header defaults to "zh-CN" to match the key-email dispatch convention.
// Exported for the other key-authenticated entry (MCP), which hands the
// locale to the same IP-binding policy.
func ParseAcceptLang(header string) string {
	if header == "" || strings.Contains(header, "zh") {
		return "zh-CN"
	}
	return "en"
}

// RequireModel checks if the API key allows the requested model.
// Must be placed after Auth middleware. Reads model from request body
// without consuming it by using GetRawData + re-setting it.
//
// Known exemption (R7): /v1/batch submissions carry no top-level "model" field
// (the model lives inside the batch input file), so this check is a no-op for
// batch and AllowedModels is not enforced at submission time. Per-item model
// enforcement is deferred to upstream batch execution. This is accepted.
func RequireModel() gin.HandlerFunc {
	return func(c *gin.Context) {
		key := GetAPIKeyFromContext(c)
		if key == nil {
			c.Next()
			return
		}

		if len(key.AllowedModels) == 0 {
			c.Next()
			return
		}

		var models []string
		if err := json.Unmarshal(key.AllowedModels, &models); err != nil {
			c.Next()
			return
		}

		if len(models) == 0 {
			c.Next()
			return
		}

		// File-upload routes carry the model in a form field, which cannot be
		// JSON-parsed — for those, skip the body read entirely to avoid
		// truncating large uploads. The exemption is decided by the ROUTE,
		// never by the client-supplied Content-Type: a JSON route with a
		// spoofed multipart header used to skip this check altogether and let
		// a model-restricted key call any model (audit #10).
		if isFileUploadPath(c.Request.URL.Path) &&
			strings.HasPrefix(c.Request.Header.Get("Content-Type"), "multipart/form-data") {
			c.Next()
			return
		}

		// Read body — prefer cached bytes from ReadBody middleware
		bodyBytes := GetBodyBytes(c)
		if bodyBytes == nil {
			var err error
			bodyBytes, err = io.ReadAll(io.LimitReader(c.Request.Body, 10<<20))
			if err != nil {
				c.Next()
				return
			}
			c.Request.Body.Close()
			c.Request.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}

		var body struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(bodyBytes, &body) != nil || body.Model == "" {
			c.Next()
			return
		}

		allowed := false
		for _, m := range models {
			if m == body.Model {
				allowed = true
				break
			}
		}

		if !allowed {
			c.JSON(http.StatusForbidden, gin.H{
				"type":  "error",
				"error": gin.H{"type": "permission_error", "message": "model not allowed for this key"},
			})
			c.Abort()
			return
		}

		c.Next()
	}
}

// RequireRoute checks if the API key allows the requested route type.
// routeType should be "anthropic" or "openai".
func RequireRoute(routeType string) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := GetAPIKeyFromContext(c)
		if key == nil {
			c.Next()
			return
		}

		if len(key.AllowedRoutes) == 0 {
			c.Next()
			return
		}

		var routes []string
		if err := json.Unmarshal(key.AllowedRoutes, &routes); err != nil {
			c.Next()
			return
		}

		if len(routes) == 0 {
			c.Next()
			return
		}

		allowed := false
		for _, r := range routes {
			if r == routeType {
				allowed = true
				break
			}
		}

		if !allowed {
			c.JSON(http.StatusForbidden, gin.H{
				"type":  "error",
				"error": gin.H{"type": "permission_error", "message": "route not allowed for this key"},
			})
			c.Abort()
			return
		}

		c.Next()
	}
}

func extractAPIKey(c *gin.Context) string {
	apiKey := c.GetHeader("x-api-key")
	if apiKey == "" {
		auth := c.GetHeader("Authorization")
		if strings.HasPrefix(auth, "Bearer ") {
			apiKey = strings.TrimPrefix(auth, "Bearer ")
		}
	}
	return apiKey
}

// isLocalhost reports whether the client IP is a loopback address.
func isLocalhost(ip string) bool {
	return ip == "127.0.0.1" || ip == "::1" || ip == "[::1]"
}

// ExtractAPIKey extracts the API key from x-api-key header or Authorization Bearer token.
func ExtractAPIKey(c *gin.Context) string {
	return extractAPIKey(c)
}

// GetAPIKeyFromContext retrieves the validated API key from gin context.
func GetAPIKeyFromContext(c *gin.Context) *model.APIKey {
	val, exists := c.Get("api_key")
	if !exists {
		return nil
	}
	key, ok := val.(*model.APIKey)
	if !ok {
		return nil
	}
	return key
}
