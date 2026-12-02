package mcp

import (
	"fmt"
	"net/http"

	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// KeyValidator validates raw API keys against the database.
type KeyValidator = middleware.KeyValidator

// errKeyExpired aliases service.ErrKeyExpired for package-local tests.
var errKeyExpired = service.ErrKeyExpired

func writeMCPAdmissionDenial(c *gin.Context, denial *middleware.KeyAdmissionDenial) {
	if denial.RetryAfter != "" {
		c.Header("Retry-After", denial.RetryAfter)
	}
	if denial.Code == middleware.KeyDenyOrgDisabled {
		c.JSON(http.StatusForbidden, gin.H{"error": denial.Message})
	} else {
		c.JSON(http.StatusForbidden, gin.H{"error": denial.Message, "error_code": string(denial.Code)})
	}
	c.Abort()
}

// MCPAuth authenticates MCP-surface requests through the same shared
// AuthenticateAPIKey + CheckKeyAdmission pipeline as gateway Auth and debug
// replay: deny is deny, and the MCP surface never widens admission.
func MCPAuth(configAuthKey string, keySvc KeyValidator, rdb *redis.Client, ipPolicy service.IPPolicy, windowPolicy service.KeyWindowPolicy, orgStatus middleware.OrgStatusChecker) gin.HandlerFunc {
	authCfg := middleware.KeyAuthConfig{
		ConfigAuthKey: configAuthKey,
		Validator:     keySvc,
		RDB:           rdb,
		Policies: middleware.KeyAdmissionPolicies{
			OrgStatus: orgStatus,
			IP:        ipPolicy,
			Window:    windowPolicy,
			Surface:   "mcp",
		},
	}

	return func(c *gin.Context) {
		outcome := middleware.AuthenticateAPIKey(c, authCfg)
		switch outcome.Status {
		case middleware.KeyAuthOKDatabase:
			c.Set("api_key", outcome.Key)
			c.Set("api_key_id", outcome.Key.ID)
			c.Set("auth_via", "database")
			c.Next()
		case middleware.KeyAuthOKConfig:
			c.Set("auth_via", "config")
			c.Next()
		case middleware.KeyAuthMissing:
			c.JSON(http.StatusUnauthorized, gin.H{"error": "missing API key"})
			c.Abort()
		case middleware.KeyAuthDenied:
			writeMCPAdmissionDenial(c, outcome.Denial)
		case middleware.KeyAuthBackendUnavailable:
			c.Header("Retry-After", "2")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication temporarily unavailable, retry"})
			c.Abort()
		case middleware.KeyAuthExpired:
			c.JSON(http.StatusForbidden, gin.H{"error": "api key has expired"})
			c.Abort()
		default:
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid API key"})
			c.Abort()
		}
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
