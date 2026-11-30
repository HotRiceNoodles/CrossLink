package mcp

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// KeyValidator validates raw API keys against the database.
type KeyValidator interface {
	Validate(ctx context.Context, rawKey string) (*model.APIKey, error)
}

// ErrKeyExpired is returned when the API key has expired.
var errKeyExpired = errors.New("api key expired")

// MCPAuth authenticates MCP-surface requests with the same admission as the
// gateway Auth middleware: deny is deny, the MCP surface does not widen it.
//
// ipPolicy enforces a key's IP binding — a key restricted to certain client
// addresses must not reach MCP from anywhere else (review H1). nil = no
// restriction. rdb backs the per-IP auth-failure counter that
// middleware.AuthFailureLimit reads; mount that ahead of this middleware, as
// on the gateway groups. nil rdb uses the in-process counter.
//
// windowPolicy mirrors the gateway Auth seam (design:
// docs/design/api-key-time-window-control.md §5): a time-window-restricted
// key must be denied here too. nil policy = no restriction.
//
// orgStatus enforces the tenant-disablement boundary the gateway and admin
// surfaces already enforce: a key whose organization is disabled is refused
// here too (audit #28 — the MCP surface used to be the one place a disabled
// tenant's keys still worked). nil = no check.
func MCPAuth(configAuthKey string, keySvc KeyValidator, rdb *redis.Client, ipPolicy service.IPPolicy, windowPolicy service.KeyWindowPolicy, orgStatus middleware.OrgStatusChecker) gin.HandlerFunc {
	return func(c *gin.Context) {
		apiKey := middleware.ExtractAPIKey(c)
		if apiKey == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "missing API key"})
			c.Abort()
			return
		}

		// Try database key validation first
		if keySvc != nil {
			key, err := keySvc.Validate(c.Request.Context(), apiKey)
			if err == nil && key != nil {
				if orgStatus != nil && key.OrgID != nil && *key.OrgID != 0 {
					if org := orgStatus.Get(c.Request.Context(), *key.OrgID); org != nil && org.Status != 1 {
						c.JSON(http.StatusForbidden, gin.H{"error": "organization is disabled"})
						c.Abort()
						return
					}
				}
				// IP binding runs ahead of the time window, as on the gateway.
				if ipPolicy != nil {
					if err := ipPolicy.Check(key, c.ClientIP(), middleware.ParseAcceptLang(c.GetHeader("Accept-Language"))); err != nil {
						slog.Warn("ip binding denied",
							"surface", "mcp", "key_id", key.ID, "key_prefix", key.KeyPrefix, "client_ip", c.ClientIP())
						c.JSON(http.StatusForbidden, gin.H{"error": "forbidden", "error_code": "ip_binding_denied"})
						c.Abort()
						return
					}
				}
				if windowPolicy != nil {
					if werr := windowPolicy.Check(key, time.Now()); werr != nil {
						var twe *service.TimeWindowError
						if !errors.As(werr, &twe) {
							twe = &service.TimeWindowError{Invalid: true}
						}
						if twe.Invalid {
							middleware.RecordTimeWindowDenial("invalid")
							c.JSON(http.StatusForbidden, gin.H{"error": "api key time-window policy is invalid; contact an administrator", "error_code": "time_window_invalid"})
							c.Abort()
							return
						}
						middleware.RecordTimeWindowDenial("denied")
						msg := "API key is outside its allowed time windows."
						if !twe.NextOpen.IsZero() {
							msg = fmt.Sprintf("API key is outside its allowed time windows. Next open at %s.", middleware.FormatWallClock(twe.NextOpen, twe.TZ))
							if wait := time.Until(twe.NextOpen); wait > 0 {
								if wait > 24*time.Hour {
									wait = 24 * time.Hour
								}
								c.Header("Retry-After", fmt.Sprintf("%d", int(wait.Seconds()+0.5)))
							}
						}
						c.JSON(http.StatusForbidden, gin.H{"error": msg, "error_code": "time_window_denied"})
						c.Abort()
						return
					}
				}
				middleware.ClearAuthFailures(rdb, c.ClientIP(), "")
				c.Set("api_key", key)
				c.Set("api_key_id", key.ID)
				c.Set("auth_via", "database")
				c.Next()
				return
			}
			if errors.Is(err, service.ErrAuthUnavailable) {
				// Authentication BACKEND failure (DB unreachable / query
				// error) — not a credential verdict: same 503 as the gateway,
				// and never counted as an auth failure, so a valid key
				// recovers on its own once the backend is back.
				c.Header("Retry-After", "2")
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication temporarily unavailable, retry"})
				c.Abort()
				return
			}
			if errors.Is(err, errKeyExpired) || errors.Is(err, service.ErrKeyExpired) {
				c.JSON(http.StatusForbidden, gin.H{"error": "api key has expired"})
				c.Abort()
				return
			}
		}

		// Fallback to config auth key
		if configAuthKey != "" && subtle.ConstantTimeCompare([]byte(apiKey), []byte(configAuthKey)) == 1 {
			middleware.ClearAuthFailures(rdb, c.ClientIP(), "")
			c.Set("auth_via", "config")
			c.Next()
			return
		}

		// Counted per IP; AuthFailureLimit then locks the IP after enough
		// failures, exactly as for a rejected gateway request.
		middleware.RecordAuthFailure(rdb, c.ClientIP(), 15*time.Minute, "")
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid API key"})
		c.Abort()
	}
}

func MCPRateLimit(limiter *RateLimiter) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := c.ClientIP()
		if keyID, exists := c.Get("api_key_id"); exists {
			if id, ok := keyID.(int64); ok {
				key = fmt.Sprintf("key:%d", id)
			}
		}
		if !limiter.Allow(key) {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "rate limit exceeded"})
			c.Abort()
			return
		}
		c.Next()
	}
}
